package telemetry

import (
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"
)

// The diagnostic bounds process identity collection and signals when a
// consumer needs additional correlation data.
func TestDeriveBackendPIDsSignalTruncation(t *testing.T) {
	var logs strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx, timing := StartDeriveTiming(t.Context())
	for _, pid := range []uint32{1, 1, 2, 3, 4, 5, 6, 7, 8, 9} {
		timing.RecordSQL(DeriveSQLRead, time.Millisecond, pid)
	}
	timing.Log(ctx, "receipt", 12, true)
	var event struct {
		PIDs      []uint32 `json:"postgres_backend_pids"`
		Truncated bool     `json:"postgres_backend_pids_truncated"`
	}
	if err := json.Unmarshal([]byte(logs.String()), &event); err != nil {
		t.Fatal(err)
	}
	if !event.Truncated || !slices.Equal(event.PIDs, []uint32{1, 2, 3, 4, 5, 6, 7, 8}) {
		t.Fatalf("backend correlation = %+v, want eight unique PIDs and truncation", event)
	}
}
