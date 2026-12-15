package client

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestDecideWrite 覆盖写入决策矩阵，重点是H2回归：
// 同尺寸但校验不等时必须截断重写（旧实现会append导致目标翻倍损坏）。
func TestDecideWrite(t *testing.T) {
	cases := []struct {
		name         string
		srcSize, dst int64
		prefixOK     bool
		wantFrom     int64
		wantTrunc    bool
	}{
		{"empty target fresh write", 100, 0, true, 0, false},
		{"equal size mismatch must truncate (H2)", 100, 100, true, 0, true},
		{"source smaller than target truncates", 50, 100, true, 0, true},
		{"head-verified fragment resumes", 100, 40, true, 40, false},
		{"target is not a fragment must rewrite", 100, 6, false, 0, true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			from, trunc := decideWrite(c.srcSize, c.dst, c.prefixOK)
			if from != c.wantFrom || trunc != c.wantTrunc {
				t.Fatalf("decideWrite(%d,%d,%v) = (%d,%trunc), want (%d,%trunc)",
					c.srcSize, c.dst, c.prefixOK, from, trunc, c.wantFrom, c.wantTrunc)
			}
		})
	}
}

func TestSamePrefixBytes(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, content []byte) *File {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, content, os.ModePerm); err != nil {
			t.Fatal(err)
		}
		f, err := NewLocal().newFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}

	src := write("src", bytes.Repeat([]byte("A"), 1024))

	t.Run("matching heads", func(t *testing.T) {
		dst := write("dst-match", []byte("AAAABB"))
		if !samePrefixBytes(src, dst, 4) {
			t.Fatal("identical first bytes must be recognized as fragment")
		}
	})

	t.Run("diverging heads rejected", func(t *testing.T) {
		dst := write("dst-diverge", []byte("AAABBB"))
		if samePrefixBytes(src, dst, 4) {
			t.Fatal("heads diverging within probe window must be rejected")
		}
	})

	t.Run("missing target treated as mismatch", func(t *testing.T) {
		dst := &File{Path: filepath.Join(dir, "does-not-exist"), client: NewLocal()}
		if samePrefixBytes(src, dst, 4) {
			t.Fatal("unreadable target must fail closed (rewrite), not resume")
		}
	})
}
