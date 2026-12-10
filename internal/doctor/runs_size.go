package doctor

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
)

// DefaultRunsWarnBytes is the size of .mill/runs above which the runs size check warns.
const DefaultRunsWarnBytes int64 = 1 << 30

// RunsSizeHint is the next step the runs size check suggests above its threshold.
const RunsSizeHint = "run mill gc to remove old run logs"

// checkRunsSize reports the size of the runs directory and warns above warnAt.
func checkRunsSize(runs string, warnAt int64) Check {
	c := Check{Name: "runs size"}
	n, err := DirSize(runs)
	switch {
	case err != nil:
		c.Status, c.Detail = Warn, fmt.Sprintf("measure %s: %v; check its permissions", runs, err)
	case n > warnAt:
		c.Status, c.Detail = Warn, fmt.Sprintf("%s takes %s (above %s): %s", runs, HumanBytes(n), HumanBytes(warnAt), RunsSizeHint)
	default:
		c.Status, c.Detail = OK, fmt.Sprintf("%s takes %s", runs, HumanBytes(n))
	}
	return c
}

// DirSize sums the sizes of the regular files under dir, walking with filepath.WalkDir,
// which never follows symbolic links: a link counts as its own size, not its target's. A
// missing dir is 0 bytes.
func DirSize(dir string) (int64, error) {
	var n int64
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == dir && errors.Is(err, fs.ErrNotExist) {
				return fs.SkipAll
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil // removed while walking
		}
		if err != nil {
			return err
		}
		n += info.Size()
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// HumanBytes formats n bytes with one decimal in the largest unit of 1024 that keeps the
// value at least 1, e.g. "2.1 GB" or "512 B".
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTP"[exp])
}
