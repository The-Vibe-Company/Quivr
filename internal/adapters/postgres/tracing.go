package postgres

import (
	"context"
	"strings"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type querySpanKey struct{}
type deriveQueryKey struct{}
type deriveAcquireKey struct{}

type deriveQueryTiming struct {
	start time.Time
	op    telemetry.DeriveOperation
	pid   uint32
}

func deriveBackendPID(conn *pgx.Conn) uint32 {
	if conn == nil {
		return 0
	}
	return conn.PgConn().PID()
}

func deriveQueryOperation(sql string) telemetry.DeriveOperation {
	sql = strings.ToUpper(sql)
	switch {
	case strings.Contains(sql, "PG_ADVISORY"), strings.Contains(sql, "PG_TRY_ADVISORY"):
		return telemetry.DeriveSQLAdvisory
	case strings.Contains(sql, "FOR UPDATE"), strings.Contains(sql, "FOR SHARE"), strings.Contains(sql, "FOR NO KEY UPDATE"), strings.Contains(sql, "FOR KEY SHARE"):
		return telemetry.DeriveSQLRowLock
	}
	verb := strings.TrimSpace(sql)
	if end := strings.IndexAny(verb, " \t\r\n;"); end >= 0 {
		verb = verb[:end]
	}
	switch verb {
	case "SELECT", "SHOW":
		return telemetry.DeriveSQLRead
	case "COMMIT":
		return telemetry.DeriveSQLCommit
	case "BEGIN", "ROLLBACK", "SAVEPOINT", "RELEASE":
		return telemetry.DeriveSQLTransaction
	case "INSERT", "UPDATE", "DELETE", "MERGE":
		return telemetry.DeriveSQLWrite
	default:
		return telemetry.DeriveSQLOther
	}
}

// AttachDependencyMetrics installs the PostgreSQL query/batch counter (and OTel
// tracer when telemetry export is enabled) onto a pool configuration.
func AttachDependencyMetrics(cfg *pgxpool.Config, metrics *telemetry.DependencyMetrics) {
	if cfg == nil {
		return
	}
	if metrics == nil && !telemetry.Enabled() {
		return
	}
	cfg.ConnConfig.Tracer = queryTracer{metrics: metrics}
}

// queryTracer deliberately never records SQL, parameters, DSNs or error text.
// This covers queries issued on a pool or its transactions, including batches.
type queryTracer struct {
	metrics *telemetry.DependencyMetrics
}

func (t queryTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	t.metrics.Record(telemetry.DependencyPostgres, telemetry.ProtocolWire, telemetry.OpQuery)
	if telemetry.DeriveTimingFrom(ctx) != nil {
		ctx = context.WithValue(ctx, deriveQueryKey{}, deriveQueryTiming{time.Now(), deriveQueryOperation(data.SQL), deriveBackendPID(conn)})
	}
	if !telemetry.Enabled() {
		return ctx
	}
	ctx, span := telemetry.Start(ctx, "postgres.query", trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attribute.String("db.system.name", "postgresql")))
	return context.WithValue(ctx, querySpanKey{}, span)
}

func (queryTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if start, ok := ctx.Value(deriveQueryKey{}).(deriveQueryTiming); ok {
		op := start.op
		// For a successful CTE, PostgreSQL reports the outer command in
		// its tag. Keep an unknown command unclassified on failure.
		if op == telemetry.DeriveSQLOther {
			tag := data.CommandTag
			switch {
			case tag.Select():
				op = telemetry.DeriveSQLRead
			case tag.Insert(), tag.Update(), tag.Delete(), strings.HasPrefix(tag.String(), "MERGE "):
				op = telemetry.DeriveSQLWrite
			}
		}
		telemetry.DeriveTimingFrom(ctx).RecordSQL(op, time.Since(start.start), start.pid)
	}
	if span, ok := ctx.Value(querySpanKey{}).(trace.Span); ok {
		telemetry.Fail(span, data.Err)
		span.End()
	}
}

func (t queryTracer) TraceBatchStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	t.metrics.Record(telemetry.DependencyPostgres, telemetry.ProtocolWire, telemetry.OpBatch)
	if telemetry.DeriveTimingFrom(ctx) != nil {
		op := telemetry.DeriveSQLBatch
		if data.Batch != nil {
			for _, query := range data.Batch.QueuedQueries {
				kind := deriveQueryOperation(query.SQL)
				if kind == telemetry.DeriveSQLAdvisory || kind == telemetry.DeriveSQLRowLock {
					op = telemetry.DeriveSQLBatchWithLock
					break
				}
			}
		}
		ctx = context.WithValue(ctx, deriveQueryKey{}, deriveQueryTiming{time.Now(), op, deriveBackendPID(conn)})
	}
	if !telemetry.Enabled() {
		return ctx
	}
	ctx, span := telemetry.Start(ctx, "postgres.batch", trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attribute.String("db.system.name", "postgresql")))
	return context.WithValue(ctx, querySpanKey{}, span)
}

func (t queryTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {
	t.metrics.Record(telemetry.DependencyPostgres, telemetry.ProtocolWire, telemetry.OpBatchQuery)
}

func (queryTracer) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchEndData) {
	if start, ok := ctx.Value(deriveQueryKey{}).(deriveQueryTiming); ok {
		telemetry.DeriveTimingFrom(ctx).RecordSQL(start.op, time.Since(start.start), start.pid)
	}
	if span, ok := ctx.Value(querySpanKey{}).(trace.Span); ok {
		telemetry.Fail(span, data.Err)
		span.End()
	}
}

func (queryTracer) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	if telemetry.DeriveTimingFrom(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, deriveAcquireKey{}, time.Now())
}

func (queryTracer) TraceAcquireEnd(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireEndData) {
	if start, ok := ctx.Value(deriveAcquireKey{}).(time.Time); ok {
		telemetry.DeriveTimingFrom(ctx).Record(telemetry.DerivePoolAcquire, time.Since(start))
	}
}
