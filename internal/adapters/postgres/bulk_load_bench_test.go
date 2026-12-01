package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BenchmarkBulkLoad uses a disposable migrated PostgreSQL database. Run with
// -run '^$' -bench '^BenchmarkBulkLoad$' -benchtime 1x. PostgreSQL 17 with
// pg_stat_statements preloaded reports execution costs for each measured lane.
func BenchmarkBulkLoad(b *testing.B) {
	const completions = 2048
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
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
	var version string
	if err := pool.QueryRow(ctx, `SHOW server_version`).Scan(&version); err != nil {
		b.Fatal(err)
	}
	b.Logf("PostgreSQL %s", version)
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
 left(regexp_replace(query,'\s+',' ','g'),120),sum(calls) OVER ()::bigint,sum(total_exec_time) OVER ()
 FROM pg_stat_statements
 WHERE dbid=(SELECT oid FROM pg_database WHERE datname=current_database())
 AND query NOT LIKE '%FROM pg_stat_activity%'
 AND query NOT LIKE '%SELECT pg_stat_statements_reset%'
 ORDER BY total_exec_time DESC LIMIT 10`)
		if err != nil {
			b.Fatal(err)
		}
		defer rows.Close()
		var allCalls int64
		var allTime float64
		for rows.Next() {
			var calls, spill int64
			var total, mean float64
			var query string
			if err := rows.Scan(&calls, &total, &mean, &spill, &query, &allCalls, &allTime); err != nil {
				b.Fatal(err)
			}
			b.Logf("calls=%d total_ms=%.2f mean_ms=%.3f temp_blks_written=%d %s", calls, total, mean, spill, query)
		}
		if err := rows.Err(); err != nil {
			b.Fatal(err)
		}
		if allCalls == 0 {
			b.Fatal("no PostgreSQL statement statistics collected")
		}
		b.Logf("statement_calls=%d statement_ms=%.2f", allCalls, allTime)
	}
	resetStats := func() {
		exec(`SELECT pg_stat_statements_reset(0,(SELECT oid FROM pg_database WHERE datname=current_database()),0)`)
	}
	snapshots := QueueSnapshots{Pool: pool}
	drain := func(b *testing.B) int {
		b.Helper()
		for passes := 1; ; passes++ {
			more, err := snapshots.ReconcileParallelQueue(ctx, queueMaintenancePage)
			if err != nil {
				b.Fatal(err)
			}
			if !more {
				return passes
			}
		}
	}
	checkBacklog := func(b *testing.B, phase string, want int) {
		b.Helper()
		var maintained, canonical int
		err := pool.QueryRow(ctx, `SELECT
 (SELECT COALESCE(sum(pending),0)::int FROM queue_backlog_totals WHERE queue='bulk'),
 (SELECT count(DISTINCT version_id) FROM ingestion_evaluations WHERE organization='bench' AND work_queue='bulk' AND state='queued')`).Scan(&maintained, &canonical)
		if err != nil || maintained != want || canonical != want {
			b.Fatalf("%s bulk backlog maintained=%d canonical=%d, want %d (err %v)", phase, maintained, canonical, want, err)
		}
		b.Logf("%s bulk backlog maintained=%d canonical=%d", phase, maintained, canonical)
	}
	b.Run("completion", func(b *testing.B) {
		if b.N != 1 {
			b.Fatal("use -benchtime 1x (2048 completions per sample)")
		}
		exec(`INSERT INTO parallel_queue_observations(organization,record_id,changed_at,dirty_since)
 SELECT organization,record_id,clock_timestamp(),clock_timestamp() FROM ingestion_evaluations WHERE state='queued'`)
		drain(b)
		checkBacklog(b, "before completion", completions)
		cfg := pool.Config()
		const concurrency = 16
		const application = "quivr-bulk-load-completion"
		cfg.MaxConns = concurrency
		cfg.ConnConfig.RuntimeParams["application_name"] = application
		workersPool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			b.Fatal(err)
		}
		defer workersPool.Close()
		store := IngestionEvaluationStore{Pool: workersPool}
		// Open the worker connections outside the timed window.
		connections := make([]*pgxpool.Conn, 0, concurrency)
		for range concurrency {
			conn, err := workersPool.Acquire(ctx)
			if err != nil {
				for _, open := range connections {
					open.Release()
				}
				b.Fatal(err)
			}
			connections = append(connections, conn)
		}
		for _, conn := range connections {
			conn.Release()
		}
		observer, err := pool.Acquire(ctx)
		if err != nil {
			b.Fatal(err)
		}
		defer observer.Release()
		resetStats()

		var next atomic.Int64
		var workers sync.WaitGroup
		stop, sampled := make(chan struct{}), make(chan bulkLoadLockSamples, 1)
		go func() { sampled <- sampleBulkLoadLocks(ctx, observer, application, stop) }()
		b.ResetTimer()
		for range concurrency {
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
		close(stop)
		locks := <-sampled
		if locks.err != nil || locks.samples == 0 {
			b.Fatalf("lock sampling: samples=%d err=%v", locks.samples, locks.err)
		}
		b.ReportMetric(float64(locks.waiters)*float64(bulkLoadSamplePeriod.Milliseconds()), "estimated-lock-wait-backend-ms")
		b.Logf("lock samples=%d nonzero=%d peak_waiters=%d", locks.samples, locks.nonzero, locks.peak)
		b.ReportMetric(float64(b.Elapsed().Microseconds())/completions, "µs/completion")
		b.Log("Producer statements")
		report(b)

		var maintained, dirty int
		var oldestAgeMS float64
		err = pool.QueryRow(ctx, `SELECT
 (SELECT COALESCE(sum(pending),0)::int FROM queue_backlog_totals WHERE queue='bulk'),
 count(*),COALESCE(EXTRACT(EPOCH FROM statement_timestamp()-min(dirty_since))*1000,0)::double precision
 FROM parallel_queue_observations WHERE organization='bench' AND revision<>applied_revision`).Scan(&maintained, &dirty, &oldestAgeMS)
		if err != nil || (dirty != 0 && dirty != completions) || maintained != dirty {
			b.Fatalf("before drain bulk backlog=%d dirty=%d, want both 0 (synchronous) or %d (deferred), err=%v", maintained, dirty, completions, err)
		}
		b.Logf("before drain bulk backlog=%d dirty=%d oldest_dirty_ms=%.2f", maintained, dirty, oldestAgeMS)

		resetStats()
		started := time.Now()
		passes := drain(b)
		drainTime := time.Since(started)
		b.ReportMetric(float64(drainTime.Microseconds())/1000, "ms/drain")
		b.ReportMetric(float64((b.Elapsed()+drainTime).Microseconds())/1000, "ms/with-drain")
		b.Logf("Drain statements (%d passes including empty check, if any)", passes)
		report(b)
		checkBacklog(b, "after drain", 0)
		err = pool.QueryRow(ctx, `SELECT count(*) FROM parallel_queue_observations WHERE revision<>applied_revision`).Scan(&dirty)
		if err != nil || dirty != 0 {
			b.Fatalf("remaining dirty records=%d (err %v)", dirty, err)
		}
	})

	b.Run("facets", func(b *testing.B) {
		store := RecordStore{Pool: pool}
		q := content.FacetQuery{
			Records: content.RecordQuery{CorpusIDs: []string{"corpus"}, FilterRoutes: []content.CatalogFilterRoute{{CorpusID: "corpus", GenerationID: "gen"}}},
			Fields: []content.FacetField{
				{Field: "category", Type: "string", Limit: 32},
				{Field: "topics", Type: "string_array", Limit: 10},
				{Field: "slug", Type: "string", Limit: 10},
				{Field: "source", Type: "string", Limit: 10},
				{Field: "date", Type: "datetime", Interval: "day", Limit: 10},
			},
		}
		journal := JournalStore{Pool: pool}
		publisher, err := pool.Begin(ctx)
		if err != nil {
			b.Fatal(err)
		}
		defer publisher.Rollback(context.WithoutCancel(ctx))

		// Hold a real writer transaction open across the reads. The metadata
		// trigger updates the filter values alongside the canonical JSON.
		tag, err := publisher.Exec(ctx, `UPDATE projection_metadata SET data=jsonb_set(data,'{category}','"group-2"')
 WHERE organization='bench' AND generation_id='gen' AND version_id='version_'||md5('1')`)
		if err != nil || tag.RowsAffected() != 1 {
			b.Fatalf("publication metadata rows=%d, err=%v", tag.RowsAffected(), err)
		}
		var position int64
		err = publisher.QueryRow(ctx, `WITH writer AS MATERIALIZED (SELECT pg_current_xact_id() AS xid)
 INSERT INTO change_events(organization,sequence,event_id,corpus_id,event_type,resource_type,resource_id,writer_xid)
 SELECT 'bench',nextval('change_event_positions'),'publication','corpus','record.accepted','record','record_'||md5('1'),xid
 FROM writer RETURNING sequence`).Scan(&position)
		if err != nil {
			b.Fatal(err)
		}
		advance := func() {
			b.Helper()
			if _, err := journal.Advance(ctx); err != nil {
				b.Fatal(err)
			}
		}
		advance() // Sample a barrier while the lower-position writer is open.
		advance() // Try to publish that barrier while the writer is still open.
		status, err := journal.Status(ctx)
		if err != nil || !status.Parallel || status.PublishedThrough >= position || status.AllocatedThrough <= position {
			b.Fatalf("expected sampled publication blocked by position %d, status=%+v err=%v", position, status, err)
		}

		// Run both measured reads before the rest of the parity probes.
		read := func(b *testing.B, query content.FacetQuery) []content.Facet {
			b.Helper()
			got, err := store.CountFacets(ctx, "bench", query)
			if err != nil {
				b.Fatal(err)
			}
			return got
		}
		measure := func(name string, query content.FacetQuery) []content.Facet {
			b.Helper()
			var got []content.Facet
			var measured bool
			if !b.Run(name, func(b *testing.B) {
				if b.N != 1 {
					b.Fatal("use -benchtime 1x (one facet query per sample)")
				}
				resetStats()
				b.ResetTimer()
				got = read(b, query)
				b.StopTimer()
				report(b)
				measured = true
			}) {
				b.FailNow()
			}
			if !measured {
				// A sub-benchmark filter can omit one lane. Its untimed
				// result still supplies the publication parity check.
				got = read(b, query)
			}
			return got
		}
		singleQuery := q
		singleQuery.Fields = q.Fields[:1]
		single := measure("single", singleQuery)
		multi := measure("multi", q)
		checkFacets := func(phase string, single, multi []content.Facet, group1, group2 int64) {
			b.Helper()
			if len(multi) != len(q.Fields) {
				b.Fatalf("%s facet fields=%d, want %d", phase, len(multi), len(q.Fields))
			}
			for i, field := range q.Fields {
				if i != 0 {
					singleQuery.Fields = q.Fields[i : i+1]
					single = read(b, singleQuery)
				}
				if len(single) != 1 || multi[i].Field != field.Field || len(multi[i].Buckets) == 0 || !reflect.DeepEqual(single[0], multi[i]) {
					b.Fatalf("%s %s facet mismatch: single=%+v multi=%+v", phase, field.Field, single, multi[i])
				}
			}
			counts := map[string]int64{}
			for _, bucket := range multi[0].Buckets {
				value, ok := bucket.Value.(string)
				if !ok {
					b.Fatalf("%s category bucket value=%v (%T), want string", phase, bucket.Value, bucket.Value)
				}
				counts[value] = bucket.Count
			}
			if counts["group-1"] != group1 || counts["group-2"] != group2 {
				b.Fatalf("%s category counts=%v, want group-1=%d group-2=%d", phase, counts, group1, group2)
			}
			data, err := json.Marshal(multi)
			if err != nil {
				b.Fatal(err)
			}
			b.Logf("%s facets single/multi match (fields=%d sha256=%x)", phase, len(multi), sha256.Sum256(data))
		}
		checkFacets("before publication", single, multi, 7813, 7813)
		if err = publisher.Commit(ctx); err != nil {
			b.Fatal(err)
		}
		advance()
		status, err = journal.Status(ctx)
		if err != nil || status.PublishedThrough < position {
			b.Fatalf("expected published position %d, status=%+v err=%v", position, status, err)
		}
		singleQuery.Fields = q.Fields[:1]
		checkFacets("after publication", read(b, singleQuery), read(b, q), 7812, 7814)
	})
}

const bulkLoadSamplePeriod = 5 * time.Millisecond

type bulkLoadLockSamples struct {
	samples, waiters, nonzero, peak int
	err                             error
}

// Sample heavyweight Lock waits on completion backends only. The estimate is
// in backend-ms (simultaneous waits add); waits shorter than a tick can be missed.
func sampleBulkLoadLocks(ctx context.Context, observer *pgxpool.Conn, application string, stop <-chan struct{}) bulkLoadLockSamples {
	ticker := time.NewTicker(bulkLoadSamplePeriod)
	defer ticker.Stop()
	var samples bulkLoadLockSamples
	for {
		select {
		case <-stop:
			return samples
		case <-ctx.Done():
			samples.err = ctx.Err()
			return samples
		case <-ticker.C:
			var waiting int
			err := observer.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
 WHERE datname=current_database() AND application_name=$1 AND wait_event_type='Lock'`, application).Scan(&waiting)
			if err != nil {
				samples.err = err
				return samples
			}
			samples.samples++
			samples.waiters += waiting
			samples.peak = max(samples.peak, waiting)
			if waiting > 0 {
				samples.nonzero++
			}
		}
	}
}
