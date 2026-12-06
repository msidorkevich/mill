package store

import (
	"context"
	"fmt"
	"hash/fnv"
	"strconv"
)

// ChangeToken returns a cheap token that moves whenever the store changes: two equal tokens
// mean nothing was written in between. It combines SQLite's PRAGMA data_version (moved by
// commits of other connections, i.e. other mill processes), total_changes() (rows this
// connection changed) and the latest event seq. Compare tokens only for equality.
func (s *Store) ChangeToken(ctx context.Context) (int64, error) {
	var version int64
	if err := s.db.QueryRowContext(ctx, "PRAGMA data_version").Scan(&version); err != nil {
		return 0, fmt.Errorf("read the store's data version: %w", err)
	}
	var changes, seq int64
	if err := s.db.QueryRowContext(ctx,
		"SELECT total_changes(), COALESCE((SELECT MAX(seq) FROM events), 0)").Scan(&changes, &seq); err != nil {
		return 0, fmt.Errorf("read the store's change counters: %w", err)
	}
	h := fnv.New64a()
	for _, v := range []int64{version, changes, seq} {
		h.Write([]byte(strconv.FormatInt(v, 10) + ","))
	}
	return int64(h.Sum64()), nil
}
