package config

import "testing"

// Removing files has to be asked for by name.
func TestUploadSweepDeletesOnlyWhenToldTo(t *testing.T) {
	for value, want := range map[string]string{
		"": UploadSweepReport, "report": UploadSweepReport, "off": UploadSweepOff,
		"delete": UploadSweepDelete, " DELETE ": UploadSweepDelete,
		"true": UploadSweepReport, "on": UploadSweepReport, "delet": UploadSweepReport,
	} {
		if got := uploadSweepMode(value); got != want {
			t.Errorf("UPLOAD_SWEEP_MODE=%q gave %q, want %q", value, got, want)
		}
	}
}
