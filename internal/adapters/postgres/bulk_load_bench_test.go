package postgres

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BenchmarkBulkLoad uses a disposable migrated PostgreSQL database. Run with
// -run '^$' -bench '^BenchmarkBulkLoad$' -benchtime 1x. PostgreSQL 17 with
// pg_stat_statements preloaded reports execution costs for each measured lane.
func BenchmarkBulkLoad(b *testing.B) {
	const completions = 2048
	ctx := context.Background()
	pool := queueWorkPool(b, ctx)
	if err := Migrate(ctx, pool); err != nil {
		b.Fatal(err)
	}
	if err := EnsureIndexes(ctx, pool); err != nil {
		b.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		b.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			b.Fatal(err)
		}
	}
	exec(`CREATE EXTENSION IF NOT EXISTS pg_stat_statements`)
	exec(`INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval) VALUES('bench','corpus','corpus','\x','Corpus','{}');
INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length) VALUES('bench','blob','key','digest',1);
INSERT INTO pipeline_plans(id) VALUES('plan');
INSERT INTO plugin_registrations(id,plugin_id,version,endpoint,manifest_digest,contributions,roles,state)
 VALUES('registration','plugin','1','http://example.test','digest','{}','{}','active');
INSERT INTO projection_generations(id,collection,profile_version) VALUES('gen','collection','v1')`)
	exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
 SELECT 'bench','record_'||md5(i::text),'corpus','source',i,'version_'||md5(i::text)
 FROM generate_series(1,250000) i`)
	exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,provenance,text_blob_id,manifest_blob_id,baseline_ready,enrichment_state)
 SELECT organization,current_version_id,id,'slot','digest',1,'','{}','blob','blob',true,'succeeded' FROM records`)
	exec(`INSERT INTO projection_metadata(organization,version_id,generation_id,data)
 SELECT 'bench','version_'||md5(i::text),'gen',
 jsonb_build_object('category','group-'||(i%32),'topics',ARRAY['topic-'||(i%128),'topic-'||(i%256)],
 'slug',md5(i::text),'source','source-'||(i%6000),'date','2026-01-01T12:34:56.789Z','other',
 ARRAY(SELECT md5((i+k)::text) FROM generate_series(1,8) k))
 FROM generate_series(1,250000) i`)
	exec(`INSERT INTO ingestion_evaluations(organization,id,record_id,version_id,generation_id,plugin_id,registration_id,plan_id,spaces,state,work_queue)
 SELECT 'bench',i::text,'record_'||md5(i::text),'version_'||md5(i::text),'gen','plugin','registration','plan','{}',
 CASE WHEN i<=2048 THEN 'queued' ELSE 'succeeded' END,'bulk'
 FROM generate_series(1,250000) i`)
	exec(`INSERT INTO ingestion_receipts(organization,id,request_key,canonical_request,command,corpus_id,record_id,acceptance_order,slot,digest,state,outcome)
 SELECT organization,id,id,'\x','{}', 'corpus',record_id,1,'slot','digest',
 CASE WHEN id::int<=2048 AND id::int%8=0 THEN 'pending' ELSE 'resolved' END,
 CASE WHEN id::int<=2048 AND id::int%8=0 THEN NULL ELSE 'created' END FROM ingestion_evaluations`)
	exec(`INSERT INTO change_journal_publication(singleton,parallel) VALUES(true,true) ON CONFLICT(singleton) DO UPDATE SET parallel=true`)
	exec(`VACUUM ANALYZE`)
	report := func(b *testing.B) {
		b.Helper()
		rows, err := pool.Query(ctx, `SELECT calls,round(total_exec_time::numeric,2),round(mean_exec_time::numeric,3),temp_blks_written,
 left(regexp_replace(query,'\s+',' ','g'),100) FROM pg_stat_statements
 WHERE dbid=(SELECT oid FROM pg_database WHERE datname=current_database())
 ORDER BY total_exec_time DESC LIMIT 10`)
		if err != nil {
			b.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var calls, spill int64
			var total, mean float64
			var query string
			if err := rows.Scan(&calls, &total, &mean, &spill, &query); err != nil {
				b.Fatal(err)
			}
			b.Logf("calls=%d total_ms=%.2f mean_ms=%.3f temp_blks_written=%d %s", calls, total, mean, spill, query)
		}
		if err := rows.Err(); err != nil {
			b.Fatal(err)
		}
	}
	resetStats := func() {
		exec(`SELECT pg_stat_statements_reset(0,(SELECT oid FROM pg_database WHERE datname=current_database()),0)`)
	}
	snapshots := QueueSnapshots{Pool: pool}
	drain := func(b *testing.B) {
		b.Helper()
		for {
			more, err := snapshots.ReconcileParallelQueue(ctx, queueMaintenancePage)
			if err != nil {
				b.Fatal(err)
			}
			if !more {
				return
			}
		}
	}
	checkBacklog := func(b *testing.B, want int) {
		b.Helper()
		var count int
		err := pool.QueryRow(ctx, `SELECT COALESCE(sum(pending),0)::int FROM queue_backlog_totals WHERE queue='bulk'`).Scan(&count)
		if err != nil || count != want {
			b.Fatalf("bulk backlog=%d, want %d (err %v)", count, want, err)
		}
	}
	b.Run("completion", func(b *testing.B) {
		if b.N != 1 {
			b.Fatal("use -benchtime 1x (2048 completions per sample)")
		}
		exec(`INSERT INTO parallel_queue_observations(organization,record_id,changed_at,dirty_since)
 SELECT organization,record_id,clock_timestamp(),clock_timestamp() FROM ingestion_evaluations WHERE state='queued'`)
		drain(b)
		checkBacklog(b, completions)
		resetStats()
		cfg := pool.Config()
		cfg.MaxConns = 16
		workersPool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			b.Fatal(err)
		}
		defer workersPool.Close()
		store := IngestionEvaluationStore{Pool: workersPool}
		var next atomic.Int64
		var workers sync.WaitGroup
		b.ResetTimer()
		for range 16 {
			workers.Go(func() {
				for i := next.Add(1); i <= completions; i = next.Add(1) {
					if err := store.CompleteIngestionEvaluation(ctx, "bench", fmt.Sprint(i), "succeeded", nil); err != nil {
						b.Error(err)
						return
					}
				}
			})
		}
		workers.Wait()
		b.StopTimer()
		b.ReportMetric(float64(b.Elapsed().Microseconds())/completions, "µs/completion")
		b.Log("Producer statements")
		report(b)

		resetStats()
		started := time.Now()
		drain(b)
		drainTime := time.Since(started)
		b.ReportMetric(float64(drainTime.Microseconds())/1000, "ms/drain")
		b.ReportMetric(float64((b.Elapsed()+drainTime).Microseconds())/1000, "ms/with-drain")
		checkBacklog(b, 0)
		var dirty int
		err = pool.QueryRow(ctx, `SELECT count(*) FROM parallel_queue_observations WHERE revision<>applied_revision`).Scan(&dirty)
		if err != nil || dirty != 0 {
			b.Fatalf("remaining dirty records=%d (err %v)", dirty, err)
		}
		b.Log("Drain statements")
		report(b)
	})
	b.Run("facets", func(b *testing.B) {
		store := RecordStore{Pool: pool}
		q := content.FacetQuery{
			Records: content.RecordQuery{CorpusIDs: []string{"corpus"}, FilterRoutes: []content.CatalogFilterRoute{{CorpusID: "corpus", GenerationID: "gen"}}},
			Fields: []content.FacetField{
				{Field: "category", Type: "string", Limit: 10},
				{Field: "topics", Type: "string_array", Limit: 10},
				{Field: "slug", Type: "string", Limit: 10},
				{Field: "source", Type: "string", Limit: 10},
				{Field: "date", Type: "datetime", Interval: "day", Limit: 10},
			},
		}
		resetStats()
		b.ResetTimer()
		for b.Loop() {
			facets, err := store.CountFacets(ctx, "bench", q)
			if err != nil || len(facets) != len(q.Fields) || len(facets[0].Buckets) != 10 {
				b.Fatalf("exact facet count: %v, fields=%d", err, len(facets))
			}
		}
		report(b)

		tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			b.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if err = customPlans(ctx, tx); err != nil {
			b.Fatal(err)
		}
		sql, args, indexed, err := planFacetRows(ctx, tx, "bench", q, "")
		if err != nil {
			b.Fatal(err)
		}
		if indexed {
			if err = hashJoinsOnly(ctx, tx); err != nil {
				b.Fatal(err)
			}
		}
		rows, err := tx.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+sql, args...)
		if err != nil {
			b.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				b.Fatal(err)
			}
			if strings.Contains(line, "projection_metadata") || strings.Contains(line, "Disk") || strings.Contains(line, "Batches:") {
				b.Log(line)
			}
		}
		if err := rows.Err(); err != nil {
			b.Fatal(err)
		}
	})
}
