package journal

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Number is one figure about the journal. The package metrics knows what the labels of each one
// are called, and shows the figures to Prometheus.
type Number struct {
	Name   string
	Labels []string
	Value  float64
}

// One statement reads everything, so all figures belong to the same moment. States and kinds
// with nothing in them come with a zero. A figure that is missing then always means that nobody
// could ask.
//
// An operation gets an event when its reason changes too, so only the events that change its
// state tell how long it has been there.
const numbersQuery = `
	WITH working AS (
		SELECT o.id, o.state, max(e.occurred_at) FILTER (WHERE e.from_state IS DISTINCT FROM e.to_state) AS since,
		       min(e.occurred_at) FILTER (WHERE e.to_state = 'Approved') AS merged
		FROM platform.operations o JOIN platform.operation_events e ON e.operation_id = o.id WHERE o.closed_at IS NULL GROUP BY o.id),
	by_state AS (SELECT s.name AS state, count(o.id) AS operations, COALESCE(max(extract(epoch FROM now() - o.since)), 0) AS age
		FROM platform.operation_states s LEFT JOIN working o ON o.state = s.name WHERE s.phase <> 'closed' GROUP BY s.name),
	by_kind AS (SELECT k.kind, count(b.id) AS jobs, COALESCE(max(extract(epoch FROM now() - COALESCE(o.closed_at, o.created_at))) FILTER (WHERE b.id IS NOT NULL), 0) AS age
		FROM unnest(ARRAY['propose', 'close_proposal']) AS k (kind) LEFT JOIN platform.outbox b ON b.kind = k.kind AND b.finished_at IS NULL
		LEFT JOIN platform.operations o ON o.id = b.operation_id GROUP BY k.kind),
	apps AS (SELECT t.name AS tenant, a.* FROM platform.application_status a JOIN platform.tenants t ON t.id = a.tenant_id WHERE a.lifecycle_state IN ('active', 'retired'))
	SELECT 'write_mode', ARRAY[m], (s.write_mode = m)::int::float8 FROM platform.platform_state s, unnest(ARRAY['open', 'restricted', 'recovery']) m
	UNION ALL SELECT 'operations', ARRAY[state], operations FROM by_state
	UNION ALL SELECT 'operation_age', ARRAY[state], age FROM by_state
	UNION ALL SELECT 'merged_age', ARRAY[]::text[], COALESCE(max(extract(epoch FROM now() - merged)), 0) FROM working
	UNION ALL SELECT 'finished', ARRAY[k.type, s.name], count(o.id) FROM unnest(ARRAY['create', 'update', 'rollback', 'decommission', 'archive']) AS k (type)
		JOIN platform.operation_states s ON s.phase = 'closed' LEFT JOIN platform.operations o ON o.type = k.type AND o.state = s.name GROUP BY k.type, s.name
	UNION ALL SELECT 'jobs', ARRAY[kind], jobs FROM by_kind
	UNION ALL SELECT 'job_age', ARRAY[kind], age FROM by_kind
	UNION ALL SELECT 'apps', ARRAY[tenant, status, COALESCE(reason, '')], count(*) FROM apps GROUP BY tenant, status, reason
	UNION ALL SELECT 'observation_age', ARRAY[tenant], max(extract(epoch FROM now() - observed_at)) FROM apps WHERE observed_at IS NOT NULL GROUP BY tenant
	UNION ALL SELECT 'changed_outside', ARRAY[name], (outside_commit IS NOT NULL)::int FROM platform.tenants WHERE status = 'Active'
	UNION ALL SELECT 'emergency_access', ARRAY[tenant], extract(epoch FROM expires_at) FROM platform.open_obstacles WHERE kind = 'emergency_access'
	UNION ALL SELECT 'write_transaction_age', ARRAY[]::text[], platform.oldest_write_transaction()
	UNION ALL SELECT 'hidden_events', ARRAY[]::text[], count(*) FROM (SELECT transaction FROM platform.operation_events ORDER BY number DESC LIMIT 1000) newest
		WHERE transaction >= pg_snapshot_xmin(pg_current_snapshot())
	UNION ALL SELECT 'bytes', ARRAY[]::text[], pg_database_size(current_database())`

// Numbers returns the journal in figures. They name no app, no person and no operation.
func (j *Journal) Numbers(ctx context.Context) ([]Number, error) {
	return rows(ctx, j, pgx.RowToStructByPos[Number], numbersQuery)
}
