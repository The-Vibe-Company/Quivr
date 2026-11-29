package signals

import (
	"context"
	"errors"
)

// ReportSchemaVersion is the version of the SignalReport JSON layout. It is
// bumped when a field is renamed, removed or changes meaning; adding an
// optional (omitempty) field does not bump it.
const ReportSchemaVersion = 1

// FramingStatus says what happened to the optional framing step of a report.
// It is empty (and omitted from JSON) when no Framer was supplied, so a
// report built without one is byte-identical whatever the endpoint does.
type FramingStatus string

// Framing statuses.
const (
	// FramingApplied: the report carries a Framing.
	FramingApplied FramingStatus = "applied"
	// FramingUnavailable: timeout, network failure, HTTP 408/429/5xx or a
	// cancelled context. Retrying later may work.
	FramingUnavailable FramingStatus = "unavailable"
	// FramingUnauthorized: the endpoint refused the bearer token.
	FramingUnauthorized FramingStatus = "unauthorized"
	// FramingRejected: the endpoint refused the request (another 4xx, a
	// redirect) or the record has no text to frame.
	FramingRejected FramingStatus = "rejected"
	// FramingInvalidAnswer: the endpoint answered with a malformed or
	// out-of-range payload.
	FramingInvalidAnswer FramingStatus = "invalid_answer"
)

// SignalReport is the deterministic JSON envelope of one record: the 0-GPU
// Evaluate output plus an optional framing. Marshaling it with encoding/json
// always yields the same bytes for the same value: fixed field order, no maps.
//
//	{
//	  "schema_version": 1,
//	  "record_id": "a1",
//	  "signals": {"relation": "breaking_new", ...},
//	  "framing": {"tone": "neutral", ...},      // only when framing was applied
//	  "framing_status": "applied"               // only when a Framer was supplied
//	}
//
// Everything in it is an observable fact about text, vectors, timestamps,
// emitters and wording. It carries no truth, credibility or bias verdict.
type SignalReport struct {
	SchemaVersion int            `json:"schema_version"`
	RecordID      string         `json:"record_id"`
	Signals       Result         `json:"signals"`
	Framing       *FramingResult `json:"framing,omitempty"`
	FramingStatus FramingStatus  `json:"framing_status,omitempty"`
}

// BuildReport runs Evaluate, then, when framer is not nil, asks it for the
// record's framing. A framing failure never fails the report: the signals are
// returned without Framing and FramingStatus says why, so a caller keeps its
// pure CPU path when the endpoint is down. Only an Evaluate error (invalid
// config or record) is returned as an error. A nil framer skips the network.
func BuildReport(ctx context.Context, rec Record, neighbors []Neighbor, cfg Config, framer *Framer) (SignalReport, error) {
	res, err := Evaluate(rec, neighbors, cfg)
	if err != nil {
		return SignalReport{}, err
	}
	report := SignalReport{SchemaVersion: ReportSchemaVersion, RecordID: rec.ID, Signals: res}
	if framer == nil {
		return report, nil
	}
	framing, err := framer.Frame(ctx, rec)
	if err != nil {
		report.FramingStatus = framingStatus(err)
		return report, nil
	}
	report.Framing = &framing
	report.FramingStatus = FramingApplied
	return report, nil
}

func framingStatus(err error) FramingStatus {
	switch {
	case errors.Is(err, ErrFramingUnauthorized):
		return FramingUnauthorized
	case errors.Is(err, ErrFramingInvalidAnswer):
		return FramingInvalidAnswer
	case errors.Is(err, ErrFramingRejected), errors.Is(err, ErrInvalidRecord):
		return FramingRejected
	default:
		return FramingUnavailable
	}
}
