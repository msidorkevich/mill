package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// BaseRerun returns the data of the newest base-rerun event of the repository at root for the
// full head SHA head; ok is false when there is none.
func (s *Store) BaseRerun(ctx context.Context, root, head string) (d BaseRerunData, ok bool, err error) {
	ok, err = s.latestBaseRerunEvent(ctx, "base-rerun", root, head, &d)
	if err != nil {
		return BaseRerunData{}, false, err
	}
	return d, ok, nil
}

// BaseRerunFailed returns the data of the newest base-rerun-failed event of the repository at
// root for the full head SHA head; ok is false when there is none.
func (s *Store) BaseRerunFailed(ctx context.Context, root, head string) (d BaseRerunFailedData, ok bool, err error) {
	ok, err = s.latestBaseRerunEvent(ctx, "base-rerun-failed", root, head, &d)
	if err != nil {
		return BaseRerunFailedData{}, false, err
	}
	return d, ok, nil
}

// latestBaseRerunEvent decodes the data of the newest event of kind for root and head into dst.
func (s *Store) latestBaseRerunEvent(ctx context.Context, kind, root, head string, dst any) (bool, error) {
	var seq int64
	var data string
	err := s.db.QueryRowContext(ctx, `SELECT seq, data FROM events WHERE kind = ?
		AND json_extract(data, '$.root') = ? AND json_extract(data, '$.head_sha') = ?
		ORDER BY seq DESC LIMIT 1`, kind, root, head).Scan(&seq, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the %s events of %s at %s: %w; check that the mill database is readable and retry", kind, root, head, err)
	}
	if err := json.Unmarshal([]byte(data), dst); err != nil {
		return false, fmt.Errorf("unreadable data of %s event %d of %s at %s: %w; the event was written with data that does not match its kind", kind, seq, root, head, err)
	}
	return true, nil
}
