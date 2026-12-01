package delta

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"
)

func TestApplyChainChecksFreeSpaceBeforeUnpacking(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sized     bool
		free      int64
		wantSpace bool
	}{
		{name: "short", sized: true, free: 1 << 20, wantSpace: true},
		{name: "enough", sized: true, free: 1 << 40},
		{name: "unsized", sized: false, free: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tmp := filepath.Join(dir, "tmp")
			if err := os.Mkdir(tmp, 0755); err != nil {
				t.Fatal(err)
			}
			base := makeMender(t, filepath.Join(dir, "base.mender"), sumA)
			d := makeNamedDelta(t, filepath.Join(dir, "a.delta"), sumA, sumB, "", "")
			if tc.sized {
				d = makeDelta(t, filepath.Join(dir, "a.delta"), sumA, sumB)
			}

			a := NewApplier(log.New(io.Discard, "", 0), tmp)
			a.freeSpace = func(string) (int64, error) { return tc.free, nil }
			err := a.ApplyChain(context.Background(), base, []string{d}, filepath.Join(dir, "out.mender"), func(int, string) {})
			if got := errors.Is(err, ErrInsufficientSpace); got != tc.wantSpace {
				t.Fatalf("ApplyChain() = %v, want insufficient space %v", err, tc.wantSpace)
			}
			if !tc.wantSpace {
				return
			}
			if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
				t.Fatalf("work dir created before the space check: %v", entries)
			}
		})
	}
}
