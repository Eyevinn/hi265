package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRefusedTileGridLeavesNoFile covers a tile grid the picture cannot hold,
// which only the encoder refuses. hi265gen created the output and wrote the
// parameter sets unchecked before the first slice refused the grid, so a 9x1
// grid over 8 CTB columns left a 69-byte Annex-B file, or a 717-byte MP4 init
// segment, behind.
func TestRefusedTileGridLeavesNoFile(t *testing.T) {
	for _, ext := range []string{"265", "mp4"} {
		dir := t.TempDir()
		out := filepath.Join(dir, "refused."+ext)
		err := run([]string{appName, "-smpte", "-w", "128", "-h", "64", "-tiles", "9x1", "-o", out})
		if want := "9x1 tiles over 8x4 CTBs"; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err %v, want one containing %q", ext, err, want)
		}
		if _, err := os.Stat(out); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: the output exists after the grid was refused (stat: %v)", ext, err)
		}

		// One tile per CTB is the most the picture holds, and is written.
		out = filepath.Join(dir, "most."+ext)
		if err := run([]string{appName, "-smpte", "-w", "128", "-h", "64", "-tiles", "8x4", "-o", out}); err != nil {
			t.Errorf("%s: 8x4 tiles: %v", ext, err)
		} else if fi, err := os.Stat(out); err != nil || fi.Size() == 0 {
			t.Errorf("%s: 8x4 tiles wrote no output (stat: %v)", ext, err)
		}
	}
}
