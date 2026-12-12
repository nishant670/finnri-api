package http

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
)

type uploadWorld struct {
	attachmentWorld
	cfg *config.Config
}

func newUploadWorld(t *testing.T) uploadWorld {
	t.Helper()
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	var server *Server
	var cfg *config.Config
	world := uploadWorld{attachmentWorld: attachmentWorld{
		router: smokeRouter(t, func(s *Server, c *config.Config) { server, cfg = s, c }),
	}}
	world.cfg = cfg
	world.router.POST("/test/upload", server.handleUpload)
	world.router.POST("/test/authed-upload", AuthMiddleware(), server.handleUpload)
	world.router.DELETE("/v1/user", AuthMiddleware(), server.deleteUser)
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(uploadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	world.owner, world.ownerToken = createPaidBillingTestUserSession(t)
	world.member, world.memberToken = createPaidBillingTestUserSession(t)
	return world
}

func (w uploadWorld) tryUpload(t *testing.T, token string) (int, string) {
	t.Helper()
	request := uploadRequest(t, "receipt.png", "image/png", pngBytes())
	request.URL.Path = "/test/authed-upload"
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	w.router.ServeHTTP(response, request)
	return response.Code, response.Body.String()
}

func (w uploadWorld) uploadAs(t *testing.T, token string) string {
	t.Helper()
	status, body := w.tryUpload(t, token)
	if status != http.StatusOK {
		t.Fatalf("upload: %d %s", status, body)
	}
	_, after, _ := strings.Cut(body, `"url":"`)
	url, _, _ := strings.Cut(after, `"`)
	return url
}

func storedFiles(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir(uploadDir)
	if err != nil {
		t.Fatal(err)
	}
	files := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			files++
		}
	}
	return files
}

func inTrash(url string) bool {
	_, err := os.Stat(filepath.Join(uploadTrashDir, filepath.Base(url)))
	return err == nil
}

func uploadRow(t *testing.T, url string) (models.Upload, bool) {
	t.Helper()
	var rows []models.Upload
	if err := database.DB.Where("name = ?", filepath.Base(url)).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		return models.Upload{}, false
	}
	return rows[0], true
}

// oldFile puts a file on disk dated the given age, with no record of it, as
// everything uploaded before the table existed is.
func oldFile(t *testing.T, age time.Duration) string {
	t.Helper()
	name, err := randomUploadName(".png")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(uploadDir, name)
	if err := os.WriteFile(path, pngBytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Add(-age)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	return "https://api.example/uploads/" + name
}

const day = 24 * time.Hour

func TestUploadIsRecordedWithOwnerAndSize(t *testing.T) {
	w := newUploadWorld(t)
	url := w.uploadAs(t, w.ownerToken)
	row, found := uploadRow(t, url)
	if !found {
		t.Fatal("the upload was not recorded")
	}
	if row.UserID == nil || *row.UserID != w.owner.ID {
		t.Fatalf("owner = %v, want %d", row.UserID, w.owner.ID)
	}
	if row.SizeBytes != int64(len(pngBytes())) {
		t.Fatalf("size = %d, want %d", row.SizeBytes, len(pngBytes()))
	}
	if row.CreatedAt.IsZero() || row.ReferencedAt != nil || row.Scope != "" {
		t.Fatalf("unexpected row for a fresh upload: %+v", row)
	}

	w.createEntry(t, w.ownerToken, url)
	row, _ = uploadRow(t, url)
	if row.Scope != "entry" || row.ReferencedAt == nil {
		t.Fatalf("after saving: scope=%q referenced_at=%v", row.Scope, row.ReferencedAt)
	}
}

func TestUploadQuotas(t *testing.T) {
	const mb = int64(1 << 20)
	for _, test := range []struct {
		name       string
		set        func(cfg *config.Config)
		seeded     models.Upload
		wantStatus int
		wantError  string
	}{
		{"total files", func(c *config.Config) { c.UploadQuotaFiles = 1 },
			models.Upload{SizeBytes: 10, CreatedAt: time.Now().Add(-48 * time.Hour)},
			http.StatusRequestEntityTooLarge, "upload_storage_full"},
		{"total size", func(c *config.Config) { c.UploadQuotaMB = 1 },
			models.Upload{SizeBytes: mb, CreatedAt: time.Now().Add(-48 * time.Hour)},
			http.StatusRequestEntityTooLarge, "upload_storage_full"},
		{"daily files", func(c *config.Config) { c.UploadDailyQuotaFiles = 1 },
			models.Upload{SizeBytes: 10, CreatedAt: time.Now().Add(-time.Hour)},
			http.StatusTooManyRequests, "upload_daily_limit"},
		{"daily size", func(c *config.Config) { c.UploadDailyQuotaMB = 1 },
			models.Upload{SizeBytes: mb, CreatedAt: time.Now().Add(-time.Hour)},
			http.StatusTooManyRequests, "upload_daily_limit"},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := newUploadWorld(t)
			test.set(w.cfg)
			seeded := test.seeded
			seeded.Name = strings.Repeat("a", 32) + ".png"
			seeded.UserID = &w.owner.ID
			mustCreate(t, &seeded)

			before := storedFiles(t)
			status, body := w.tryUpload(t, w.ownerToken)
			if status != test.wantStatus || !strings.Contains(body, test.wantError) {
				t.Fatalf("got %d %s", status, body)
			}
			if !strings.Contains(body, `"message"`) {
				t.Fatalf("the app shows message; none in %s", body)
			}
			if storedFiles(t) != before {
				t.Fatal("a refused upload was written to disk")
			}
			var rows int64
			database.DB.Model(&models.Upload{}).Where("user_id = ?", w.owner.ID).Count(&rows)
			if rows != 1 {
				t.Fatalf("a refused upload left a record: %d rows", rows)
			}
			// Somebody else's allowance is their own.
			if status, body := w.tryUpload(t, w.memberToken); status != http.StatusOK {
				t.Fatalf("another account was refused: %d %s", status, body)
			}
		})
	}
}

func TestUploadQuotaAllowsTheLastFileAndZeroMeansNoLimit(t *testing.T) {
	w := newUploadWorld(t)
	for range 3 {
		w.uploadAs(t, w.ownerToken)
	}
	w.cfg.UploadQuotaFiles = 4
	w.uploadAs(t, w.ownerToken)
	if status, _ := w.tryUpload(t, w.ownerToken); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("the fifth file: %d", status)
	}
}

// Left over from SEC-14: a file no record names could still be taken by anyone
// who knew its name.
func TestUnusedUploadBelongsToWhoeverUploadedIt(t *testing.T) {
	w := newUploadWorld(t)
	url := w.uploadAs(t, w.ownerToken)

	status, body := w.request(t, http.MethodPost, "/v1/entries", w.memberToken, entryPayload(url))
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("another user took a fresh upload: %d %s", status, body)
	}
	w.createEntry(t, w.ownerToken, url)
}

func TestOwnerlessUnusedFile(t *testing.T) {
	w := newUploadWorld(t)
	// A tray saved before this release may still be waiting to send its file.
	recent := oldFile(t, 2*day)
	forgotten := oldFile(t, 40*day)
	if _, err := backfillUploadRecords(); err != nil {
		t.Fatal(err)
	}
	w.createEntry(t, w.memberToken, recent)
	status, body := w.request(t, http.MethodPost, "/v1/entries", w.memberToken, entryPayload(forgotten))
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("a long-orphaned file was taken: %d %s", status, body)
	}
}

func TestBackfillRecordsEveryFileWithItsOwner(t *testing.T) {
	w := newUploadWorld(t)
	inEntry, inBill, inGroup, inFeedback, orphan := oldFile(t, 90*day), oldFile(t, 80*day), oldFile(t, 70*day), oldFile(t, 60*day), oldFile(t, 50*day)
	w.forceSecondReference(t, w.owner.ID, inEntry)
	mustCreate(t, &models.SplitBill{UserID: w.member.ID, Title: "b", TotalAmount: 100, Currency: "INR", Date: "2026-11-01", Attachment: inBill})
	mustCreate(t, &models.SplitGroup{UserID: w.owner.ID, Name: "g", Kind: "trip", PhotoURL: inGroup})
	mustCreate(t, &models.Feedback{UserID: w.member.ID, Type: "bug", Title: "t", Message: "m", Attachments: models.StringArray{inFeedback}})
	for _, stray := range []string{".write-probe", "1712345_receipt.jpg"} {
		if err := os.WriteFile(filepath.Join(uploadDir, stray), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before := storedFiles(t)

	recorded, err := backfillUploadRecords()
	if err != nil || recorded != 5 {
		t.Fatalf("recorded %d, %v; want 5", recorded, err)
	}
	for _, want := range []struct {
		url, scope string
		owner      *uint
		age        time.Duration
	}{
		{inEntry, "entry", &w.owner.ID, 90 * day},
		{inBill, "split_bill", &w.member.ID, 80 * day},
		{inGroup, "group_photo", &w.owner.ID, 70 * day},
		{inFeedback, "feedback", &w.member.ID, 60 * day},
		{orphan, "", nil, 50 * day},
	} {
		row, found := uploadRow(t, want.url)
		if !found {
			t.Fatalf("%q file not recorded", want.scope)
		}
		if row.Scope != want.scope || (row.UserID == nil) != (want.owner == nil) || (want.owner != nil && *row.UserID != *want.owner) {
			t.Errorf("scope=%q owner=%v, want %q %v", row.Scope, row.UserID, want.scope, want.owner)
		}
		if row.SizeBytes != int64(len(pngBytes())) {
			t.Errorf("size %d", row.SizeBytes)
		}
		if age := time.Since(row.CreatedAt); age < want.age-time.Hour || age > want.age+time.Hour {
			t.Errorf("%q dated %v ago, want the file's own date %v", want.scope, age, want.age)
		}
	}
	if again, err := backfillUploadRecords(); err != nil || again != 0 {
		t.Fatalf("second run recorded %d, %v", again, err)
	}
	if storedFiles(t) != before {
		t.Fatal("the backfill changed the files")
	}
}

func deleting(now time.Time) uploadSweepOptions {
	// The share guard is off here: these worlds hold a handful of files, so one
	// orphan is already a large share. It has tests of its own.
	return uploadSweepOptions{Mode: config.UploadSweepDelete, Grace: 30 * day, MaxDeletes: 100, MaxSharePercent: 100, Now: now}
}

func sweep(t *testing.T, options uploadSweepOptions) uploadSweepResult {
	t.Helper()
	result, err := sweepUploads(options)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	return result
}

// sweepTwice runs a deleting sweep, then another after the confirming wait.
func sweepTwice(t *testing.T) uploadSweepResult {
	t.Helper()
	now := time.Now().UTC()
	first := sweep(t, deleting(now))
	if first.Trashed != 0 {
		t.Fatalf("the first sighting removed %d files", first.Trashed)
	}
	return sweep(t, deleting(now.Add(uploadSweepConfirmAfter+time.Hour)))
}

// anchor is one ordinary receipt, so the database is visibly not empty.
func (w uploadWorld) anchor(t *testing.T) string {
	t.Helper()
	url := oldFile(t, 90*day)
	w.forceSecondReference(t, w.owner.ID, url)
	return url
}

func TestSweepOffAndReportRemoveNothing(t *testing.T) {
	for _, mode := range []string{config.UploadSweepOff, config.UploadSweepReport, "", "DELETE ALL"} {
		t.Run("mode="+mode, func(t *testing.T) {
			w := newUploadWorld(t)
			w.anchor(t)
			orphan := oldFile(t, 90*day)
			for _, wait := range []time.Duration{0, 30 * day, 300 * day} {
				result := sweep(t, uploadSweepOptions{Mode: mode, Grace: 30 * day, MaxDeletes: 100, Now: time.Now().UTC().Add(wait)})
				if result.Trashed != 0 || result.Purged != 0 || result.Marked != 0 {
					t.Fatalf("%+v", result)
				}
				if mode != config.UploadSweepOff && result.Candidates != 1 {
					t.Fatalf("report should count the orphan: %+v", result)
				}
			}
			if !fileExists(orphan) {
				t.Fatal("a file was removed")
			}
			row, found := uploadRow(t, orphan)
			if !found || row.UnreferencedSince != nil {
				t.Fatalf("report mode should record but not mark: %v %+v", found, row)
			}
		})
	}
}

func TestSweepRemovesOnlyOldUnreferencedFilesOnTheSecondSighting(t *testing.T) {
	w := newUploadWorld(t)
	kept := w.anchor(t)
	orphan := oldFile(t, 90*day)
	young := oldFile(t, 10*day)
	unrecognised := filepath.Join(uploadDir, "old-style-name.jpg")
	if err := os.WriteFile(unrecognised, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	result := sweepTwice(t)
	if result.Trashed != 1 || result.Purged != 0 {
		t.Fatalf("%+v", result)
	}
	if fileExists(orphan) {
		t.Fatal("the orphan stayed")
	}
	// Set aside, not deleted: the file and its record are kept for a month.
	if row, found := uploadRow(t, orphan); !found || row.TrashedAt == nil || !inTrash(orphan) {
		t.Fatalf("the orphan was not set aside: found=%v row=%+v in trash=%v", found, row, inTrash(orphan))
	}
	if !fileExists(kept) || !fileExists(young) {
		t.Fatal("a file that should stay was removed")
	}
	if _, err := os.Stat(unrecognised); err != nil {
		t.Fatal("a file the server did not name was removed")
	}
}

// The grace period cannot be set below the time a stored tray may take to send.
func TestSweepGraceHasAFloor(t *testing.T) {
	w := newUploadWorld(t)
	w.anchor(t)
	orphan := oldFile(t, 5*day)
	now := time.Now().UTC()
	options := deleting(now)
	options.Grace = 0
	sweep(t, options)
	options.Now = now.Add(uploadSweepConfirmAfter + time.Hour)
	options.Grace = time.Minute
	// Only 12 days old by the second run, under the 14-day floor.
	sweep(t, options)
	if !fileExists(orphan) {
		t.Fatal("a recent file was removed")
	}
}

func TestSweepKeepsEveryReferencedFile(t *testing.T) {
	respelled := func(url string) string {
		name := filepath.Base(url)
		return "/uploads/" + strings.ToUpper(name)
	}
	encoded := func(url string) string {
		name := filepath.Base(url)
		return "/uploads/%" + hexByte(name[0]) + name[1:]
	}
	holders := map[string]func(t *testing.T, w uploadWorld, url string){
		"entry": func(t *testing.T, w uploadWorld, url string) { w.forceSecondReference(t, w.owner.ID, url) },
		"split bill": func(t *testing.T, w uploadWorld, url string) {
			mustCreate(t, &models.SplitBill{UserID: w.owner.ID, Title: "b", TotalAmount: 100, Currency: "INR", Date: "2026-11-01", Attachment: url})
		},
		"group photo": func(t *testing.T, w uploadWorld, url string) {
			mustCreate(t, &models.SplitGroup{UserID: w.owner.ID, Name: "g", Kind: "trip", PhotoURL: url})
		},
		"feedback, second file": func(t *testing.T, w uploadWorld, url string) {
			mustCreate(t, &models.Feedback{UserID: w.owner.ID, Type: "bug", Title: "t", Message: "m",
				Attachments: models.StringArray{"/uploads/other.png", url}})
		},
		"signed URL with a query": func(t *testing.T, w uploadWorld, url string) {
			w.forceSecondReference(t, w.owner.ID, url+"?sid=1&expires=2&signature=abc")
		},
		"capital spelling": func(t *testing.T, w uploadWorld, url string) { w.forceSecondReference(t, w.owner.ID, respelled(url)) },
		"encoded spelling": func(t *testing.T, w uploadWorld, url string) { w.forceSecondReference(t, w.owner.ID, encoded(url)) },
		// Places no code is known to put a file today.
		"a profile picture": func(t *testing.T, w uploadWorld, url string) {
			if err := database.DB.Model(&models.User{}).Where("id = ?", w.owner.ID).Update("profile_image", url).Error; err != nil {
				t.Fatal(err)
			}
		},
		"free text": func(t *testing.T, w uploadWorld, url string) {
			mustCreate(t, &models.Feedback{UserID: w.owner.ID, Type: "bug", Title: "t", Message: "see " + url + " please"})
		},
		"a table nobody listed": func(t *testing.T, w uploadWorld, url string) {
			for _, statement := range []string{"DROP TABLE IF EXISTS later_feature", "CREATE TABLE later_feature (payload TEXT)"} {
				if err := database.DB.Exec(statement).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := database.DB.Exec("INSERT INTO later_feature (payload) VALUES (?)", `{"file":"`+filepath.Base(url)+`"}`).Error; err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, hold := range holders {
		t.Run(name, func(t *testing.T) {
			w := newUploadWorld(t)
			w.anchor(t)
			url := oldFile(t, 90*day)
			orphan := oldFile(t, 90*day)
			hold(t, w, url)
			sweepTwice(t)
			if !fileExists(url) {
				t.Fatal("a referenced file was removed")
			}
			if fileExists(orphan) {
				t.Fatal("setup: the sweep did not run")
			}
		})
	}
}

func hexByte(b byte) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[b>>4], digits[b&0x0f]})
}

func TestSweepForgetsTheMarkWhenAFileIsUsedAgain(t *testing.T) {
	w := newUploadWorld(t)
	w.anchor(t)
	url := oldFile(t, 90*day)
	now := time.Now().UTC()
	sweep(t, deleting(now))
	entry := w.forceSecondReference(t, w.owner.ID, url)
	sweep(t, deleting(now.Add(day)))
	if row, _ := uploadRow(t, url); row.UnreferencedSince != nil {
		t.Fatal("the mark stayed on a used file")
	}
	if err := database.DB.Delete(&entry).Error; err != nil {
		t.Fatal(err)
	}
	// The wait starts again from the new sighting.
	sweep(t, deleting(now.Add(uploadSweepConfirmAfter+2*day)))
	if !fileExists(url) {
		t.Fatal("the file was removed on a fresh first sighting")
	}
}

// A database that names no file at all is more likely the wrong database than
// a volume full of rubbish.
func TestSweepRefusesWhenNothingIsReferenced(t *testing.T) {
	newUploadWorld(t)
	orphan := oldFile(t, 90*day)
	now := time.Now().UTC()
	for _, at := range []time.Time{now, now.Add(uploadSweepConfirmAfter + time.Hour)} {
		if _, err := sweepUploads(deleting(at)); err == nil {
			t.Fatal("expected the sweep to refuse")
		}
	}
	if !fileExists(orphan) {
		t.Fatal("a file was removed")
	}
}

// The wrong database may name files of its own. Only a name that matches a file
// on this volume shows the two belong together.
func TestSweepRefusesWhenNothingOnTheVolumeIsInUse(t *testing.T) {
	w := newUploadWorld(t)
	elsewhere := oldFile(t, 90*day)
	w.forceSecondReference(t, w.owner.ID, elsewhere)
	if _, err := backfillUploadRecords(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(uploadDir, filepath.Base(elsewhere))); err != nil {
		t.Fatal(err)
	}
	strangers := oldFile(t, 90*day)
	now := time.Now().UTC()
	for _, at := range []time.Time{now, now.Add(uploadSweepConfirmAfter + time.Hour)} {
		if _, err := sweepUploads(deleting(at)); !errors.Is(err, errUploadSweepNothingInUse) {
			t.Fatalf("expected the sweep to refuse, got %v", err)
		}
	}
	if !fileExists(strangers) {
		t.Fatal("a file was removed")
	}
}

// A file with no record is never removed, whatever its age.
func TestSweepNeverRemovesAFileItHasNoRecordOf(t *testing.T) {
	w := newUploadWorld(t)
	w.anchor(t)
	orphan := oldFile(t, 90*day)
	sweep(t, deleting(time.Now().UTC()))
	if err := database.DB.Where("name = ?", filepath.Base(orphan)).Delete(&models.Upload{}).Error; err != nil {
		t.Fatal(err)
	}
	// Recorded again by the backfill, so the confirming wait starts over.
	sweep(t, deleting(time.Now().UTC().Add(uploadSweepConfirmAfter+time.Hour)))
	if !fileExists(orphan) {
		t.Fatal("removed without a confirmed record")
	}
}

// The cap is for any 24 hours, not for one run: the sweep also runs each time
// the server starts, and a server can start many times in a day.
func TestSweepRemovesAtMostTheCapInADayHoweverOftenItRuns(t *testing.T) {
	w := newUploadWorld(t)
	w.anchor(t)
	for range 5 {
		oldFile(t, 90*day)
	}
	now := time.Now().UTC()
	sweep(t, deleting(now))
	ready := now.Add(uploadSweepConfirmAfter + time.Hour)
	capped := func(at time.Time) uploadSweepResult {
		options := deleting(at)
		options.MaxDeletes = 2
		return sweep(t, options)
	}
	if result := capped(ready); result.Trashed != 2 || result.Deferred != 3 {
		t.Fatalf("first run: %+v", result)
	}
	// A restart a minute later, and another near the end of the day.
	for _, wait := range []time.Duration{time.Minute, 23 * time.Hour} {
		if result := capped(ready.Add(wait)); result.Trashed != 0 || result.Deferred != 3 {
			t.Fatalf("a run %v later removed more: %+v", wait, result)
		}
	}
	if got := storedFiles(t); got != 4 {
		t.Fatalf("%d files left, want 3 orphans and the anchor", got)
	}
	if result := capped(ready.Add(25 * time.Hour)); result.Trashed != 2 || result.Deferred != 1 {
		t.Fatalf("the next day: %+v", result)
	}
}

// A table that cannot be searched might be the one naming the file.
func TestSweepRemovesNothingWhenTheSearchFails(t *testing.T) {
	w := newUploadWorld(t)
	w.anchor(t)
	orphan := oldFile(t, 90*day)
	now := time.Now().UTC()
	sweep(t, deleting(now))
	failReferenceSearch(t)
	if _, err := sweepUploads(deleting(now.Add(uploadSweepConfirmAfter + time.Hour))); err == nil {
		t.Fatal("expected an error")
	}
	if !fileExists(orphan) {
		t.Fatal("a file was removed on a partial search")
	}
}

func TestDeletedFilesAndAccountsLeaveNoRecords(t *testing.T) {
	w := newUploadWorld(t)
	used, unused := w.uploadAs(t, w.memberToken), w.uploadAs(t, w.memberToken)
	other := w.uploadAs(t, w.ownerToken)
	w.createEntry(t, w.memberToken, used)
	status, body := w.request(t, http.MethodDelete, "/v1/user", w.memberToken, nil)
	if status != http.StatusOK {
		t.Fatalf("delete account: %d %s", status, body)
	}
	if _, found := uploadRow(t, used); found || fileExists(used) {
		t.Fatal("the deleted receipt kept its file or record")
	}
	// A file the person uploaded and never attached is theirs alone: it goes too.
	if _, found := uploadRow(t, unused); found || fileExists(unused) {
		t.Fatal("an unused upload of a deleted account kept its file or record")
	}
	// The other person's files are untouched.
	if _, found := uploadRow(t, other); !found || !fileExists(other) {
		t.Fatal("deleting one account removed another person's upload")
	}
}

// failReferenceSearch makes the search fail part-way through.
func failReferenceSearch(t *testing.T) {
	t.Helper()
	previous := uploadSearchColumns
	uploadSearchColumns = func(db *gorm.DB) ([]uploadSearchColumn, error) {
		columns, err := previous(db)
		return append(columns, uploadSearchColumn{Table: "no_such_table", Column: "value"}), err
	}
	t.Cleanup(func() { uploadSearchColumns = previous })
}
