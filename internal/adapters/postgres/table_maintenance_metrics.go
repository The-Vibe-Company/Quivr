package postgres

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var maintenanceTables = []string{
	"records", "record_versions", "ingestion_receipts", "corpus_record_observations",
	"ingestion_outbox", "bulk_ingestion_outbox", "change_events",
}

var deadTupleRatio = telemetry.GaugeDefinition{
	Name: "quivr_postgres_dead_live_tuple_ratio",
	Help: "Estimated dead tuples divided by estimated live tuples (denominator at least one).",
	Unit: "1",
}

var lastVacuumAge = telemetry.GaugeDefinition{
	Name: "quivr_postgres_last_vacuum_age_seconds",
	Help: "Seconds since the last manual vacuum or autovacuum. Omitted when no vacuum is recorded.",
	Unit: "s",
}

// TableMaintenanceMetrics samples PostgreSQL's cumulative statistics for a
// fixed set of relations, without scanning content tables.
type TableMaintenanceMetrics struct{ pool *pgxpool.Pool }

func NewTableMaintenanceMetrics(pool *pgxpool.Pool) *TableMaintenanceMetrics {
	m := &TableMaintenanceMetrics{pool: pool}
	if !telemetry.Enabled() {
		return m
	}
	meter := otel.Meter("quivr")
	ratio, err := meter.Float64ObservableGauge(deadTupleRatio.Name, metric.WithDescription(deadTupleRatio.Help), metric.WithUnit(deadTupleRatio.Unit))
	if err != nil {
		otel.Handle(err)
		return m
	}
	age, err := meter.Float64ObservableGauge(lastVacuumAge.Name, metric.WithDescription(lastVacuumAge.Help), metric.WithUnit(lastVacuumAge.Unit))
	if err != nil {
		otel.Handle(err)
		return m
	}
	_, err = meter.RegisterCallback(func(ctx context.Context, observer metric.Observer) error {
		for _, sample := range m.sample(ctx) {
			table := metric.WithAttributes(attribute.String("table", sample.Table))
			observer.ObserveFloat64(ratio, sample.Ratio, table)
			if sample.Age != nil {
				observer.ObserveFloat64(age, *sample.Age, table)
			}
		}
		return nil
	}, ratio, age)
	if err != nil {
		otel.Handle(err)
	}
	return m
}

type tableMaintenanceSample struct {
	Table string
	Ratio float64
	Age   *float64
}

func (m *TableMaintenanceMetrics) sample(ctx context.Context) []tableMaintenanceSample {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := m.pool.Query(ctx, `
SELECT relname, n_dead_tup::double precision / greatest(n_live_tup, 1),
       extract(epoch FROM statement_timestamp() - greatest(last_vacuum, last_autovacuum))::double precision
FROM pg_stat_user_tables
WHERE schemaname = 'public' AND relname = ANY($1::text[])
ORDER BY relname`, maintenanceTables)
	if err != nil {
		return nil
	}
	samples, err := pgx.CollectRows(rows, pgx.RowToStructByPos[tableMaintenanceSample])
	if err != nil {
		return nil
	}
	return samples
}

func (m *TableMaintenanceMetrics) Write(ctx context.Context, w io.Writer) {
	samples := m.sample(ctx)
	if len(samples) == 0 {
		return
	}
	for _, gauge := range []telemetry.GaugeDefinition{deadTupleRatio, lastVacuumAge} {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n", gauge.Name, gauge.Help, gauge.Name)
	}
	for _, sample := range samples {
		fmt.Fprintf(w, "%s{table=%q} %g\n", deadTupleRatio.Name, sample.Table, sample.Ratio)
	}
	for _, sample := range samples {
		if sample.Age != nil {
			fmt.Fprintf(w, "%s{table=%q} %g\n", lastVacuumAge.Name, sample.Table, *sample.Age)
		}
	}
}
