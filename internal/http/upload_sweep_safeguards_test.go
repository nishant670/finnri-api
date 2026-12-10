package http

// Tests for what the 10 Dec 2026 review of the upload sweep asked for: the
// nested-path way round the storage limit, and the safeguards that had no test
// or did not exist. Each was run against the code with its safeguard taken out
// and failed; the pull request lists the runs.

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gorm.io/gorm"

	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
)

func ownedUploads(t *testing.T, userID uint) int64 {
	t.Helper()
	var rows int64
	if err := database.DB.Model(&models.Upload{}).Where("user_id = ?", userID).Count(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

func nested(url string) string {
	return "/uploads/x/" + filepath.Base(url)
}

// The limit counts rows. A record naming uploads/x/<name> named the real file to
// every lookup, and deleting that record found no file at uploads/x/<name>,
// took that for a removed file and dropped the row. Upload, save, delete,
// repeat: unlimited storage.
func TestNestedPathCannotBeSaved(t *testing.T) {
	w := newUploadWorld(t)
	w.cfg.UploadQuotaFiles = 1
	url := w.uploadAs(t, w.ownerToken)

	for _, value := range []string{
		nested(url),
		"https://api.example" + nested(url),
		"/uploads/x/y/" + filepath.Base(url),
		"/uploads/.trash/" + filepath.Base(url),
		"/uploads/x%2F" + filepath.Base(url),
	} {
		status, body := w.request(t, http.MethodPost, "/v1/entries", w.ownerToken, entryPayload(value))
		if status != http.StatusUnprocessableEntity {
			t.Fatalf("saved an entry with %q: %d %s", value, status, body)
		}
	}
	if _, found := uploadRow(t, url); !found || !fileExists(url) || ownedUploads(t, w.owner.ID) != 1 {
		t.Fatal("the refused saves changed the upload or its record")
	}
	if status, body := w.tryUpload(t, w.ownerToken); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("the file stopped counting: next upload got %d %s", status, body)
	}
	// The address the server issued still works.
	w.createEntry(t, w.ownerToken, url)
}

// The same hole from the other side, for a row that already carries such a
// path: removing the record must leave the file's row, and its count, alone.
func TestDeletingARecordWithANestedPathKeepsTheUploadRow(t *testing.T) {
	removals := map[string]func(t *testing.T, w uploadWorld, entry models.Entry){
		"delete entry": func(t *testing.T, w uploadWorld, entry models.Entry) {
			if status, body := w.request(t, http.MethodDelete, fmt.Sprintf("/v1/entries/%d", entry.ID), w.ownerToken, nil); status >= 300 {
				t.Fatalf("delete: %d %s", status, body)
			}
		},
		"replace receipt": func(t *testing.T, w uploadWorld, entry models.Entry) {
			if status, body := w.request(t, http.MethodPut, fmt.Sprintf("/v1/entries/%d", entry.ID), w.ownerToken,
				map[string]any{"attachment": ""}); status != http.StatusOK {
				t.Fatalf("replace: %d %s", status, body)
			}
		},
	}
	for name, remove := range removals {
		t.Run(name, func(t *testing.T) {
			w := newUploadWorld(t)
			url := w.uploadAs(t, w.ownerToken)
			entry := w.forceSecondReference(t, w.owner.ID, nested(url))
			w.cfg.UploadQuotaFiles = 1

			remove(t, w, entry)

			if _, found := uploadRow(t, url); !found {
				t.Fatal("the upload's record was dropped while its file is still stored")
			}
			if !fileExists(url) {
				t.Fatal("the file was removed through a path that is not its own")
			}
			if ownedUploads(t, w.owner.ID) != 1 {
				t.Fatal("the file stopped counting against its uploader")
			}
			if status, body := w.tryUpload(t, w.ownerToken); status != http.StatusRequestEntityTooLarge {
				t.Fatalf("the limit was bypassed: next upload got %d %s", status, body)
			}
		})
	}
}

// A record cannot be used to reach into the trash either.
func TestDeletingARecordCannotUnlinkAFileInTheTrash(t *testing.T) {
	w := newUploadWorld(t)
	url := w.uploadAs(t, w.ownerToken)
	if moved, err := trashUpload(filepath.Base(url), time.Now().UTC()); err != nil || !moved {
		t.Fatalf("setup: %v %v", moved, err)
	}
	entry := w.forceSecondReference(t, w.member.ID, "/uploads/.trash/"+filepath.Base(url))
	w.request(t, http.MethodDelete, fmt.Sprintf("/v1/entries/%d", entry.ID), w.memberToken, nil)
	if !inTrash(url) {
		t.Fatal("a file in the trash was unlinked through a record")
	}
	if _, found := uploadRow(t, url); !found {
		t.Fatal("the record of a file in the trash was dropped")
	}
}

// Review item 6, first of three: the mark alone is not enough. A second run
// inside the confirming wait must leave the file where it is.
func TestSweepRemovesNothingSixDaysAfterTheMark(t *testing.T) {
	w := newUploadWorld(t)
	w.anchor(t)
	orphan := oldFile(t, 90*day)
	now := time.Now().UTC()
	if first := sweep(t, deleting(now)); first.Marked != 1 {
		t.Fatalf("first run: %+v", first)
	}
	for _, wait := range []time.Duration{time.Hour, 6 * day, uploadSweepConfirmAfter - time.Minute} {
		result := sweep(t, deleting(now.Add(wait)))
		if result.Trashed != 0 || result.Purged != 0 || !fileExists(orphan) {
			t.Fatalf("%v after the mark the file was removed: %+v", wait, result)
		}
	}
	if result := sweep(t, deleting(now.Add(uploadSweepConfirmAfter+time.Hour))); result.Trashed != 1 || fileExists(orphan) {
		t.Fatalf("setup: the full wait should let it go: %+v", result)
	}
}

// hideFromSearch makes the wide search blind to one column, as it is to a record
// written after it has read that table.
func hideFromSearch(t *testing.T, table, column string) {
	t.Helper()
	previous := uploadSearchColumns
	uploadSearchColumns = func(db *gorm.DB) ([]uploadSearchColumn, error) {
		columns, err := previous(db)
		var kept []uploadSearchColumn
		for _, candidate := range columns {
			if candidate.Table != table || candidate.Column != column {
				kept = append(kept, candidate)
			}
		}
		return kept, err
	}
	t.Cleanup(func() { uploadSearchColumns = previous })
}

// Second of three: the search takes time, and a record can take the file after
// its table has been read. The file is asked about once more just before it
// goes, and that answer wins.
func TestSweepKeepsAFileNamedAfterTheSearch(t *testing.T) {
	w := newUploadWorld(t)
	w.anchor(t)
	taken, orphan := oldFile(t, 90*day), oldFile(t, 90*day)
	now := time.Now().UTC()
	if first := sweep(t, deleting(now)); first.Marked != 2 {
		t.Fatalf("first run: %+v", first)
	}

	mustCreate(t, &models.SplitBill{UserID: w.owner.ID, Title: "b", TotalAmount: 100, Currency: "INR", Date: "2026-11-01", Attachment: taken})
	hideFromSearch(t, "split_bills", "attachment")

	result := sweep(t, deleting(now.Add(uploadSweepConfirmAfter+time.Hour)))
	if !fileExists(taken) || inTrash(taken) {
		t.Fatalf("a file a record took after the search was removed: %+v", result)
	}
	if row, _ := uploadRow(t, taken); row.UnreferencedSince != nil || row.TrashedAt != nil {
		t.Fatalf("the file kept its mark after being found in use: %+v", row)
	}
	if result.Trashed != 1 || fileExists(orphan) {
		t.Fatalf("setup: the sweep did not run: %+v", result)
	}
}

// Third of three: the grace period is counted on the record and on the file,
// and either one being recent keeps the file.
func TestSweepKeepsAFileWhenEitherItsRecordOrTheFileIsRecent(t *testing.T) {
	stamp := func(t *testing.T, url string, age time.Duration) {
		t.Helper()
		at := time.Now().Add(-age)
		if err := os.Chtimes(filepath.Join(uploadDir, filepath.Base(url)), at, at); err != nil {
			t.Fatal(err)
		}
	}
	cases := map[string]func(t *testing.T, w uploadWorld) string{
		"an old record, a file written two days ago": func(t *testing.T, w uploadWorld) string {
			url := oldFile(t, 90*day)
			if _, err := backfillUploadRecords(); err != nil {
				t.Fatal(err)
			}
			stamp(t, url, 2*day)
			return url
		},
		"a record made today, a file dated long ago": func(t *testing.T, w uploadWorld) string {
			url := w.uploadAs(t, w.ownerToken)
			stamp(t, url, 90*day)
			return url
		},
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			w := newUploadWorld(t)
			w.anchor(t)
			orphan := oldFile(t, 90*day)
			url := arrange(t, w)
			// Both runs fall inside the grace period of whichever half is recent.
			result := sweepTwice(t)
			if !fileExists(url) {
				t.Fatalf("the file was removed: %+v", result)
			}
			row, found := uploadRow(t, url)
			if !found || row.UnreferencedSince != nil || row.TrashedAt != nil || row.SweepVerdict != uploadVerdictRecent {
				t.Fatalf("the file was treated as unused: found=%v %+v", found, row)
			}
			if result.Trashed != 1 || fileExists(orphan) {
				t.Fatalf("setup: the sweep did not run: %+v", result)
			}
		})
	}
}

// One reference surviving a partial restore passes the "something is in use"
// check. Too large a share looking unused at once stops the run before it marks
// or moves anything.
func TestSweepRefusesWhenTooLargeAShareLooksUnused(t *testing.T) {
	w := newUploadWorld(t)
	for range 3 {
		w.anchor(t)
	}
	orphans := []string{oldFile(t, 90*day), oldFile(t, 90*day)}
	now := time.Now().UTC()
	// Two of five is 40%.
	for _, limit := range []int{0, 20, 39} {
		for _, at := range []time.Time{now, now.Add(uploadSweepConfirmAfter + time.Hour)} {
			options := deleting(at)
			options.MaxSharePercent = limit
			result, err := sweepUploads(options)
			if !errors.Is(err, errUploadSweepTooMany) || result.Refusal != "share" {
				t.Fatalf("limit %d: expected a refusal, got %v %+v", limit, err, result)
			}
			if result.Marked != 0 || result.Trashed != 0 {
				t.Fatalf("limit %d: a refused run acted: %+v", limit, result)
			}
		}
	}
	for _, orphan := range orphans {
		if row, _ := uploadRow(t, orphan); !fileExists(orphan) || row.UnreferencedSince != nil {
			t.Fatalf("a refused run touched a file: %+v", row)
		}
	}
	// A report run says the same without failing.
	report := sweep(t, uploadSweepOptions{Mode: config.UploadSweepReport, Grace: 30 * day, MaxDeletes: 100, Now: now})
	if report.Refusal != "share" || report.Candidates != 2 {
		t.Fatalf("report: %+v", report)
	}
	// At the limit exactly, it runs.
	options := deleting(now)
	options.MaxSharePercent = 40
	if result := sweep(t, options); result.Marked != 2 {
		t.Fatalf("at the limit: %+v", result)
	}
}

// Set aside for a month, put back if anything names it, unlinked only after.
func TestTrashedFileIsRestoredWhenNamedAndUnlinkedAfterThirtyDays(t *testing.T) {
	w := newUploadWorld(t)
	w.anchor(t)
	wanted, unwanted := oldFile(t, 90*day), oldFile(t, 90*day)
	now := time.Now().UTC()
	sweep(t, deleting(now))
	trashedAt := now.Add(uploadSweepConfirmAfter + time.Hour)
	if result := sweep(t, deleting(trashedAt)); result.Trashed != 2 || result.InTrash != 2 {
		t.Fatalf("setup: %+v", result)
	}
	if fileExists(wanted) || !inTrash(wanted) || !inTrash(unwanted) {
		t.Fatal("setup: the files are not in the trash")
	}

	// Somebody still had the address. Even a report run puts the file back.
	w.forceSecondReference(t, w.owner.ID, wanted)
	report := sweep(t, uploadSweepOptions{Mode: config.UploadSweepReport, Grace: 30 * day, MaxDeletes: 100, Now: trashedAt.Add(day)})
	if report.Restored != 1 || !fileExists(wanted) || inTrash(wanted) {
		t.Fatalf("a named file stayed in the trash: %+v", report)
	}
	if row, _ := uploadRow(t, wanted); row.TrashedAt != nil || row.SweepVerdict != uploadVerdictInUse {
		t.Fatalf("the restored file's record: %+v", row)
	}

	// The other waits out the month; a report run never unlinks it.
	for _, run := range []uploadSweepOptions{
		deleting(trashedAt.Add(uploadTrashKeep - time.Hour)),
		{Mode: config.UploadSweepReport, Grace: 30 * day, MaxDeletes: 100, Now: trashedAt.Add(2 * uploadTrashKeep)},
	} {
		if result := sweep(t, run); result.Purged != 0 || !inTrash(unwanted) {
			t.Fatalf("unlinked too early or in %q mode: %+v", run.Mode, result)
		}
	}
	if result := sweep(t, deleting(trashedAt.Add(uploadTrashKeep+time.Hour))); result.Purged != 1 || inTrash(unwanted) {
		t.Fatalf("not unlinked after the month: %+v", result)
	}
	if _, found := uploadRow(t, unwanted); found {
		t.Fatal("the unlinked file kept its record")
	}
	if !fileExists(wanted) {
		t.Fatal("the restored file was removed")
	}
}

// A file in the trash has stopped counting against its owner, and goes for good
// with the account.
func TestTrashedFileDoesNotCountAndGoesWithTheAccount(t *testing.T) {
	w := newUploadWorld(t)
	url := w.uploadAs(t, w.memberToken)
	w.cfg.UploadQuotaFiles = 1
	if status, _ := w.tryUpload(t, w.memberToken); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("setup: the limit is not in force: %d", status)
	}
	if moved, err := trashUpload(filepath.Base(url), time.Now().UTC()); err != nil || !moved {
		t.Fatalf("setup: %v %v", moved, err)
	}
	w.uploadAs(t, w.memberToken)

	if status, body := w.request(t, http.MethodDelete, "/v1/user", w.memberToken, nil); status != http.StatusOK {
		t.Fatalf("delete account: %d %s", status, body)
	}
	if _, found := uploadRow(t, url); found || inTrash(url) {
		t.Fatal("a deleted account's file stayed in the trash")
	}
}

// A report run stores what it found on every row, and leaves no mark behind: a
// deleting sweep that resumes after it must wait its seven days again.
func TestReportRunRecordsItsVerdictAndClearsMarks(t *testing.T) {
	w := newUploadWorld(t)
	inUse := w.anchor(t)
	orphan, young := oldFile(t, 90*day), oldFile(t, 5*day)
	now := time.Now().UTC()
	if first := sweep(t, deleting(now)); first.Marked != 1 {
		t.Fatalf("setup: %+v", first)
	}

	reportedAt := now.Add(day)
	sweep(t, uploadSweepOptions{Mode: config.UploadSweepReport, Grace: 30 * day, MaxDeletes: 100, Now: reportedAt})
	for url, want := range map[string]string{inUse: uploadVerdictInUse, orphan: uploadVerdictUnused, young: uploadVerdictRecent} {
		row, found := uploadRow(t, url)
		if !found || row.SweepVerdict != want || row.SweepCheckedAt == nil || !row.SweepCheckedAt.Equal(reportedAt.Truncate(time.Microsecond)) {
			t.Errorf("verdict %q checked %v, want %q at the report run", row.SweepVerdict, row.SweepCheckedAt, want)
		}
		if row.UnreferencedSince != nil {
			t.Errorf("%s: a report run left a mark", want)
		}
	}

	// Back to delete long after the old mark: it starts again.
	result := sweep(t, deleting(now.Add(uploadSweepConfirmAfter+2*day)))
	if result.Trashed != 0 || result.Marked != 1 || !fileExists(orphan) {
		t.Fatalf("the old mark survived report mode: %+v", result)
	}
}

// A sweep that fails or refuses is reported, and the jobs before it still count.
func TestSweepFailureDoesNotFailTheMaintenanceRun(t *testing.T) {
	w := newUploadWorld(t)
	w.anchor(t)
	oldFile(t, 90*day)
	failReferenceSearch(t)
	result, err := runMaintenanceOnce(&config.Config{AnonymousGuestRetentionDays: 7, UploadSweepMode: config.UploadSweepReport})
	if err != nil {
		t.Fatalf("the run failed with the sweep: %v", err)
	}
	if result.UploadSweepError == nil {
		t.Fatal("the sweep's failure was not reported")
	}
}
