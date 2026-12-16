package transfer

import (
	"context"

	"github.com/chironjit/serversend/shared/source"
)

const maxSkipReasons = 20

// SkipReason counts the skipped items of one selection that share a reason,
// so thousands of skips read as a few lines instead of a row each.
type SkipReason struct {
	Reason string `json:"reason"`
	Count  int    `json:"count"`
}

// skipReasons groups a durable selection's skipped tasks, most frequent first.
func (s *durableStore) skipReasons(ctx context.Context, batch int) ([]SkipReason, error) {
	reasons := []SkipReason{}
	rows, err := s.read.QueryContext(ctx, `SELECT error,count(*) FROM transfer_tasks WHERE batch_id=? AND state='skipped' GROUP BY error ORDER BY count(*) DESC,error LIMIT ?`, batch, maxSkipReasons)
	if err != nil {
		return reasons, err
	}
	defer rows.Close()
	for rows.Next() {
		var reason SkipReason
		if err := rows.Scan(&reason.Reason, &reason.Count); err != nil {
			return reasons, err
		}
		reasons = append(reasons, reason)
	}
	return reasons, rows.Err()
}

// addSkip records one skipped item of an in-memory selection.
func (b *Batch) addSkip(skip *source.SkipError) {
	b.Skipped++
	if len(b.SkippedItems) < maxSkippedItems {
		b.SkippedItems = append(b.SkippedItems, SkippedItem{Path: skip.Path, Reason: skip.Reason})
	}
	for i := range b.SkippedReasons {
		if b.SkippedReasons[i].Reason == skip.Reason {
			b.SkippedReasons[i].Count++
			return
		}
	}
	if len(b.SkippedReasons) < maxSkipReasons {
		b.SkippedReasons = append(b.SkippedReasons, SkipReason{Reason: skip.Reason, Count: 1})
	}
}
