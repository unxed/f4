package fusefs

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestBridgeStatsReportOffAndEmpty(t *testing.T) {
	b := &bridge{}
	if got := b.statsReport(); got != "" {
		t.Fatalf("statsReport with stats disabled = %q, want empty", got)
	}

	b.statsOn = true
	if got := b.statsReport(); got != "" {
		t.Fatalf("statsReport without calls = %q, want empty", got)
	}
}

func TestBridgeTrackAndStatsReport(t *testing.T) {
	b := &bridge{statsOn: true, stats: make(map[string]*opStat)}
	finish := b.track("stat")
	finish()

	got := b.statsReport()
	for _, want := range []string{"f4 fuse: VFS calls made by this mount", "stat", "1 calls"} {
		if !strings.Contains(got, want) {
			t.Errorf("statsReport %q does not contain %q", got, want)
		}
	}
}

func TestOpenDirectWriterRejectsClosedOrUnsupportedBackend(t *testing.T) {
	b, _ := newTestBridge(t, false)
	if _, err := b.openDirectWriter(context.Background(), "/root/a.txt"); err == nil || err.Error() != "backend no longer supports positional writes" {
		t.Fatalf("openDirectWriter on unsupported backend error = %v", err)
	}

	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	if _, err := b.openDirectWriter(context.Background(), "/root/a.txt"); err != errClosed {
		t.Fatalf("openDirectWriter on closed bridge error = %v, want %v", err, errClosed)
	}
}

func TestStatsReportSortsByTotalTime(t *testing.T) {
	b := &bridge{
		statsOn: true,
		stats: map[string]*opStat{
			"slow": {calls: 1, total: 2 * time.Second},
			"fast": {calls: 1, total: time.Second},
		},
	}
	got := b.statsReport()
	if strings.Index(got, "slow") > strings.Index(got, "fast") {
		t.Fatalf("statsReport is not busiest first:\n%s", got)
	}
}
