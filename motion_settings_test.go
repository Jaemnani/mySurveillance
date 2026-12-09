package main

import (
	"path/filepath"
	"testing"
)

func TestValidateMotionSetting(t *testing.T) {
	for v, ok := range map[string]bool{"": true, "off": true, "low": true, "medium": true, "high": true, "max": false, "OFF": false} {
		c := Config{StorageDir: t.TempDir(), LimitBy: "days", MaxDays: 30,
			Cameras: []Camera{{Name: "a", Type: "rtsp", URL: "rtsp://h/x", Motion: v}}}
		if err := validateSettings(&c); (err == nil) != ok {
			t.Errorf("motion %q: err %v, want ok=%v", v, err, ok)
		}
	}
}

// Changing only the motion setting restarts the analyzer, never the recording.
func TestMotionSettingRestartsOnlyAnalyzer(t *testing.T) {
	ff := filepath.Join(t.TempDir(), "no-ffmpeg.exe") // fails to start: workers just retry
	cam := Camera{ID: "cam-a", Name: "a", Type: "rtsp", URL: "rtsp://h/cam/realmonitor?channel=1&subtype=0", Enabled: true}
	cfg := Config{StorageDir: t.TempDir(), Cameras: []Camera{cam}}
	rec, mot := newManager(), newMotionManager(func(MotionEvent) {})
	defer rec.StopAll()
	defer mot.StopAll()
	apply := func(motion string) (*worker, *motionWorker) {
		cfg.Cameras[0].Motion = motion
		rec.Apply(cfg.clone(), ff)
		mot.Apply(cfg.clone(), ff)
		return rec.workers["cam-a"], mot.workers["cam-a"]
	}
	r1, m1 := apply("")
	if r1 == nil || m1 == nil || m1.spec.Sens != "medium" {
		t.Fatalf("default: recorder %v, analyzer %+v", r1, m1)
	}
	r2, m2 := apply("high")
	if r2 != r1 || m2 == m1 || m2.spec.Sens != "high" {
		t.Errorf("high: recorder restarted=%v, analyzer restarted=%v sens=%s", r2 != r1, m2 != m1, m2.spec.Sens)
	}
	r3, m3 := apply("off")
	if r3 != r1 || m3 != nil {
		t.Errorf("off: recorder restarted=%v, analyzer %v", r3 != r1, m3)
	}
}
