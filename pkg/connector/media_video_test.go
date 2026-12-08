package connector

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	mauffmpeg "go.mau.fi/util/ffmpeg"
)

func TestPrepareLineVideoConvertsWebM(t *testing.T) {
	if !mauffmpeg.Supported() || !mauffmpeg.ProbeSupported() {
		t.Skip("ffmpeg not installed")
	}
	input := filepath.Join(t.TempDir(), "input.webm")
	err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c=red:s=64x64:d=1",
		"-c:v", "libvpx-vp9", input).Run()
	if err != nil {
		t.Skipf("failed to generate test video: %v", err)
	}
	data, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}

	origCreateTempDir := mauffmpeg.CreateTempDirFunc
	t.Cleanup(func() { mauffmpeg.CreateTempDirFunc = origCreateTempDir })
	var tempDirs []string
	mauffmpeg.CreateTempDirFunc = func(ctx context.Context, name string) (string, func(), error) {
		dir, cleanup, err := origCreateTempDir(ctx, name)
		tempDirs = append(tempDirs, name)
		return dir, cleanup, err
	}

	converted, durationMS, err := prepareLineVideo(context.Background(), data, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(converted) < 12 || string(converted[4:8]) != "ftyp" {
		t.Errorf("output isn't mp4")
	}
	if durationMS <= 0 {
		t.Errorf("unexpected duration %d", durationMS)
	}
	if len(tempDirs) < 2 || tempDirs[0] != "line-video-probe" {
		t.Errorf("temp files weren't created with CreateTempDirFunc: %v", tempDirs)
	}
}
