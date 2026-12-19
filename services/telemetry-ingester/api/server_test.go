package api

import (
	"strings"
	"testing"
)

func TestLatencyHistorySQLDeduplicatesReplays(t *testing.T) {
	for _, needle := range []string{
		"WITH deduped AS",
		"DISTINCT ON (sent_at_ns, bot_id, order_id)",
		"FROM deduped",
	} {
		if !strings.Contains(latencyHistorySQL, needle) {
			t.Fatalf("expected latencyHistorySQL to contain %q, got:\n%s", needle, latencyHistorySQL)
		}
	}
}
