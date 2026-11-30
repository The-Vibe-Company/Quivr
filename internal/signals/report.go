package signals

import (
	"context"
	"errors"
	"time"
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
//	  "signals": {"relation": "independent_corroboration", ...},
//	  "attributed_sources": [{"kind": "direct_quote", ...}], // only when some are found
//	  "quoted_count": 1,                           // only when some quotes are found
//	  "reference_record_id": "a0",                 // only when slots were compared
//	  "discrepancies": [{"kind": "numeric", ...}], // only when some differ
//	  "framing": {"tone": "neutral", ...},         // only when framing was applied
//	  "framing_status": "applied"                  // only when a Framer was supplied
//	}
//
// Everything in it is an observable fact about text, vectors, timestamps,
// emitters and wording. It carries no truth, credibility or bias verdict.
//
// Discrepancies compares the record with the lead of the event it joined: the
// earliest (PublishedAt, ID) in-window neighbor committed under
// Signals.EventID. It runs only when Config.Discrepancies is set and the
// record is a corroboration, a rewritten relay or a same-emitter update; a
// breaking_new record has no lead, and a wire_relay or same_emitter_repost
// carries text already in the event, so both skip it. ReferenceRecordID names
// the lead whenever the comparison ran, so an empty Discrepancies with a
// ReferenceRecordID means nothing differed. Each Discrepancy has side A in the
// record and side B in the lead; spans are byte offsets into Title + "\n" +
// LeadText of that side. A discrepancy says two records state different
// values, never which one is right.
type SignalReport struct {
	SchemaVersion int    `json:"schema_version"`
	RecordID      string `json:"record_id"`
	Signals       Result `json:"signals"`
	// AttributedSources and QuotedCount describe the record's own sourcing
	// marks (see ExtractAttributions); both are omitted when there are none or
	// Config.Attributions is off.
	AttributedSources []SourceAttribution `json:"attributed_sources,omitempty"`
	QuotedCount       int                 `json:"quoted_count,omitempty"`
	ReferenceRecordID string              `json:"reference_record_id,omitempty"`
	Discrepancies     []Discrepancy       `json:"discrepancies,omitempty"`
	Framing           *FramingResult      `json:"framing,omitempty"`
	FramingStatus     FramingStatus       `json:"framing_status,omitempty"`
}

// BuildReport runs Evaluate, extracts the record's quotes and attributions
// when cfg.Attributions is set, compares the record with its event lead when
// cfg.Discrepancies is set, then, when framer is not nil, asks it for the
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
	if cfg.Attributions {
		report.AttributedSources = ExtractAttributions(rec.Title, rec.LeadText)
		report.QuotedCount = quotedCount(report.AttributedSources)
	}
	if cfg.Discrepancies {
		if lead := eventLead(&rec, neighbors, &res, &cfg); lead != nil {
			report.ReferenceRecordID = lead.ID
			report.Discrepancies = DetectDiscrepancies(slotText(&rec), slotText(&lead.Record), cfg.Discrepancy)
		}
	}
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

// eventLead is the earliest (PublishedAt, ID) in-window neighbor of the event
// res joined, or nil when the relation does not call for a slot comparison.
func eventLead(rec *Record, neighbors []Neighbor, res *Result, cfg *Config) *Neighbor {
	switch res.Relation {
	case RelationBreakingNew, RelationWireRelay, RelationSameEmitterRepost:
		return nil
	}
	window := time.Duration(cfg.WindowHours) * time.Hour
	var lead *Neighbor
	for i := range neighbors {
		n := &neighbors[i]
		if n.ID == rec.ID || n.PublishedAt.Sub(rec.PublishedAt).Abs() > window || n.event() != res.EventID {
			continue
		}
		// The total order of windowed, so caller order never picks the lead.
		if lead == nil || compareNeighbors(n, lead) < 0 {
			lead = n
		}
	}
	return lead
}

// slotText is the text whose byte offsets a Discrepancy span refers to.
func slotText(r *Record) string { return r.Title + "\n" + r.LeadText }
