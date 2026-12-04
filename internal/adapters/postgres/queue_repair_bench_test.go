package postgres

import (
	"context"
	"os"
	"testing"
	"time"
)

// BenchmarkIdleQueueRepairHour replays a quiet hour starting when repair is
// due. It advances the five-minute scheduler waits by making their next page
// due after the equivalent one-second polling turns. The production SQL runs
// unchanged. Run once with -benchtime=1x against an isolated PostgreSQL with
// pg_stat_statements preloaded and track=top. Copy this file to the baseline
// to run it with the same fixture and no QUIVR_BENCH_DIRTY_REPAIR setting.
func BenchmarkIdleQueueRepairHour(b *testing.B) {
	if b.N != 1 {
		b.Fatal("run with -benchtime=1x")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()
	pool := queueWorkPool(b, ctx)
	if err := Migrate(ctx, pool); err != nil {
		b.Fatal(err)
	}
	exec := func(sql string) {
		b.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			b.Fatal(err)
		}
	}
	exec(`CREATE EXTENSION IF NOT EXISTS pg_stat_statements`)
	seedQueueCorpus(b, ctx, pool, "bench")
	// Settled records with one Version and one resolved receipt apiece.
	exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id,desired_version_id)
 SELECT 'bench',id,'corpus','bench',id,id,id FROM (
  SELECT 'record-'||lpad(i::text,9,'0') AS id FROM generate_series(1,1000100) i
 ) keys;
 INSERT INTO accepted_revisions(organization,record_id,slot,digest,version_id,acceptance_order,source_position,command,accepted_at)
 SELECT organization,id,'text','digest',id,1,'1','{}',now() FROM records;
 INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,
 text_blob_id,manifest_blob_id,provenance,baseline_ready,processing,enrichment_state)
 SELECT organization,id,id,'text','digest',1,'1','blob','blob','{}',true,'idle','idle' FROM records;
 INSERT INTO ingestion_receipts(organization,id,request_key,canonical_request,command,corpus_id,record_id,
 acceptance_order,slot,digest,version_id,state,outcome,processing)
 SELECT organization,id,id,'','{}',corpus_id,id,1,'text','digest',id,'resolved','created','idle' FROM records`)
	snapshots := QueueSnapshots{Pool: pool}
	drain := func() {
		b.Helper()
		for {
			more, err := snapshots.Maintain(ctx)
			if err != nil {
				b.Fatal(err)
			}
			if !more {
				return
			}
		}
	}
	exec(`ANALYZE`)
	drain()
	exec(`VACUUM (ANALYZE)`)
	exec(`CHECKPOINT`)
	if os.Getenv("QUIVR_BENCH_DIRTY_REPAIR") == "1" {
		exec(`UPDATE queue_backlog_bootstrap SET dirty_repair=true`)
	}

	type counters struct{ read, hit, pages, wal int64 }
	read := func(lsn string) (counters, string) {
		b.Helper()
		var n counters
		var current string
		err := pool.QueryRow(ctx, `SELECT coalesce(sum(shared_blks_read),0)::bigint,
 coalesce(sum(shared_blks_hit),0)::bigint,
 coalesce(sum(calls) FILTER (WHERE query LIKE 'SELECT organization,id FROM (%'
  OR (query LIKE 'WITH canonical AS MATERIALIZED (%' AND query LIKE '%FROM ingestion_receipts%')),0)::bigint,
 coalesce(pg_wal_lsn_diff(pg_current_wal_insert_lsn(),nullif($1,'')::pg_lsn),0)::bigint,
 pg_current_wal_insert_lsn()::text
 FROM pg_stat_statements WHERE dbid=(SELECT oid FROM pg_database WHERE datname=current_database())`, lsn).
			Scan(&n.read, &n.hit, &n.pages, &n.wal, &current)
		if err != nil {
			b.Fatal(err)
		}
		return n, current
	}

	b.ResetTimer()
	var total counters
	var elapsed time.Duration
	for elapsed < time.Hour {
		// Advance only the two streams with million-row source tables.
		// Force a finite due time so the candidate uses the audit path.
		exec(`UPDATE queue_backlog_bootstrap SET next_run=statement_timestamp();
 UPDATE queue_metric_bootstrap SET next_run=statement_timestamp() WHERE source='ingestion'`)
		start, lsn := read("")
		begin := time.Now()
		drain()
		elapsed += time.Since(begin)
		for idle := time.Second; idle < 5*time.Minute && elapsed < time.Hour; idle += time.Second {
			drain()
			elapsed += time.Second
		}
		elapsed += time.Second
		end, _ := read(lsn)
		total.read += end.read - start.read
		total.hit += end.hit - start.hit
		total.pages += end.pages - start.pages
		total.wal += end.wal
	}
	b.ReportMetric(float64(total.pages), "repair_pages/idle_hour")
	b.ReportMetric(float64(total.read), "blocks_read/idle_hour")
	b.ReportMetric(float64(total.hit), "buffer_hits/idle_hour")
	b.ReportMetric(float64(total.wal), "wal_bytes/idle_hour")
}
