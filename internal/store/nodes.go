package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thesunbg/paas/internal/proto"
)

type Node struct {
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	Address          string            `json:"address"`
	Roles            []string          `json:"roles"`
	Labels           map[string]string `json:"labels"`
	Status           string            `json:"status"`
	CPUCores         int               `json:"cpu_cores"`
	MemoryMB         int               `json:"memory_mb"`
	ReservedMB       int               `json:"reserved_mb"`
	OvercommitMemory float64           `json:"overcommit_memory"`
	OvercommitCPU    float64           `json:"overcommit_cpu"`
	Capabilities     map[string]string `json:"capabilities"`
	Usage            proto.NodeUsage   `json:"usage"`
	Version          string            `json:"version"`
	NetIndex         *int              `json:"net_index"`
	WGPublicKey      string            `json:"wg_public_key"`
	WGPort           int               `json:"wg_port"`
	Legacy           bool              `json:"legacy"` // nkey IS NULL: still on the shared cluster token, must join again
	LastSeenAt       time.Time         `json:"last_seen_at"`
	CreatedAt        time.Time         `json:"created_at"`
}

func (n *Node) HasRole(role string) bool {
	for _, r := range n.Roles {
		if r == role {
			return true
		}
	}
	return false
}

const nodeCols = `id, name, address, roles, labels, status, cpu_cores, memory_mb, reserved_mb, overcommit_memory, overcommit_cpu, capabilities, usage, version, net_index, wg_public_key, wg_port, nkey IS NULL, last_seen_at, created_at`

func scanNode(row pgx.Row) (*Node, error) {
	var n Node
	err := row.Scan(&n.ID, &n.Name, &n.Address, &n.Roles, &n.Labels, &n.Status, &n.CPUCores, &n.MemoryMB, &n.ReservedMB,
		&n.OvercommitMemory, &n.OvercommitCPU, &n.Capabilities, &n.Usage, &n.Version, &n.NetIndex, &n.WGPublicKey, &n.WGPort, &n.Legacy, &n.LastSeenAt, &n.CreatedAt)
	if err != nil {
		return nil, notFound(err)
	}
	return &n, nil
}

// allocNetIndex gives n its network index (its slice of the cluster address space) if it has none.
// The caller holds the nodes table lock.
func allocNetIndex(ctx context.Context, tx pgx.Tx, n *Node, maxNodes int) (*Node, error) {
	if n.NetIndex != nil {
		return n, nil
	}
	n, err := scanNode(tx.QueryRow(ctx, `UPDATE nodes SET net_index = (
		SELECT min(i) FROM generate_series(1, $2::int) i WHERE i NOT IN (SELECT net_index FROM nodes WHERE net_index IS NOT NULL))
		WHERE id=$1 RETURNING `+nodeCols, n.ID, maxNodes))
	if err == nil && n.NetIndex == nil {
		return nil, fmt.Errorf("cluster is full: no free node network index")
	}
	return n, err
}

// UpsertNodeLegacy registers a node by name, keeping operator-set fields (status, overcommit) on re-registration.
// Legacy: remove when no node has nkey IS NULL (plan 261017-cluster-trust). Enrolled nodes are created by
// EnrollNode and updated by UpdateNodeRegistration only.
func (s *Store) UpsertNodeLegacy(ctx context.Context, r *proto.RegisterRequest, maxNodes int) (*Node, error) {
	var n *Node
	err := pgx.BeginFunc(ctx, s.q(ctx), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `LOCK TABLE nodes IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		var err error
		n, err = scanNode(tx.QueryRow(ctx, `INSERT INTO nodes (name, address, roles, cpu_cores, memory_mb, capabilities, version, wg_public_key, wg_port, status, last_seen_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,'online',now())
		ON CONFLICT (name) DO UPDATE SET address=EXCLUDED.address, roles=EXCLUDED.roles, cpu_cores=EXCLUDED.cpu_cores,
			memory_mb=EXCLUDED.memory_mb, capabilities=EXCLUDED.capabilities, version=EXCLUDED.version,
			wg_public_key=EXCLUDED.wg_public_key, wg_port=EXCLUDED.wg_port, last_seen_at=now(),
			status = CASE WHEN nodes.status='cordoned' THEN 'cordoned' ELSE 'online' END
		RETURNING `+nodeCols, r.Name, r.Address, r.Roles, r.CPUCores, r.MemoryMB, r.Capabilities, r.Version, r.WGPublicKey, r.WGPort))
		if err != nil {
			return err
		}
		n, err = allocNetIndex(ctx, tx, n, maxNodes)
		return err
	})
	return n, err
}

// internalNkeyPrefix marks the nkey column of control plane nodes; enroll refuses those names.
const internalNkeyPrefix = "internal:"

// EnsureLocalNode creates (or finds) the row of the control plane's own embedded agent by name, with no
// join token: that agent connects with the in-process secret, not an nkey. The nkey column holds the
// sentinel "internal:<name>" (never a valid public key, so NodeByNkey cannot match a real connection);
// it keeps the node out of the "nkey IS NULL" legacy count. Roles of an existing row are refreshed.
func (s *Store) EnsureLocalNode(ctx context.Context, name string, roles []string, maxNodes int) (*Node, error) {
	var n *Node
	err := pgx.BeginFunc(ctx, s.q(ctx), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `LOCK TABLE nodes IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		var err error
		n, err = scanNode(tx.QueryRow(ctx, `INSERT INTO nodes (name, roles, nkey, status, last_seen_at) VALUES ($1,$2,$3||$1,'online',now())
			ON CONFLICT (name) DO UPDATE SET roles=EXCLUDED.roles, nkey=COALESCE(nodes.nkey, EXCLUDED.nkey)
			RETURNING `+nodeCols, name, roles, internalNkeyPrefix))
		if err != nil {
			return err
		}
		n, err = allocNetIndex(ctx, tx, n, maxNodes)
		return err
	})
	return n, err
}

// UpdateNodeRegistration refreshes the self-reported facts of an existing node and never inserts.
// Roles are deliberately not updated: they come from the join token and drive NATS permissions.
func (s *Store) UpdateNodeRegistration(ctx context.Context, id string, r *proto.RegisterRequest, maxNodes int) (*Node, error) {
	var n *Node
	err := pgx.BeginFunc(ctx, s.q(ctx), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `LOCK TABLE nodes IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		var err error
		n, err = scanNode(tx.QueryRow(ctx, `UPDATE nodes SET address=$2, cpu_cores=$3, memory_mb=$4, capabilities=$5, version=$6,
			wg_public_key=$7, wg_port=$8, last_seen_at=now(),
			status = CASE WHEN status='cordoned' THEN 'cordoned' ELSE 'online' END
			WHERE id=$1 RETURNING `+nodeCols, id, r.Address, r.CPUCores, r.MemoryMB, r.Capabilities, r.Version, r.WGPublicKey, r.WGPort))
		if err != nil {
			return err
		}
		n, err = allocNetIndex(ctx, tx, n, maxNodes)
		return err
	})
	return n, err
}

// ErrInvalidJoinToken: the token is unknown, expired or already used.
var ErrInvalidJoinToken = errors.New("invalid or expired join token")

// ErrNodeNameReserved: the name belongs to a control plane node (sentinel nkey "internal:<name>").
var ErrNodeNameReserved = errors.New("node name is reserved by a control plane node")

func (s *Store) CreateJoinToken(ctx context.Context, hash []byte, roles []string, ttl time.Duration, by string) (time.Time, error) {
	var exp time.Time
	var creator *string
	if by != "" {
		creator = &by
	}
	err := s.q(ctx).QueryRow(ctx, `INSERT INTO join_tokens (hash, roles, expires_at, created_by) VALUES ($1,$2,now()+$3::interval,$4) RETURNING expires_at`,
		hash, roles, ttl.String(), creator).Scan(&exp)
	return exp, err
}

// EnrollNode consumes the join token and creates (or re-keys) the node by name in ONE transaction,
// so a failed enroll (including a reserved name) does not burn the token. Re-enrolling an existing name keeps its id and net_index
// and returns the previous nkey ("" if it had none) so the caller can kick its connections.
func (s *Store) EnrollNode(ctx context.Context, hash []byte, name, nkey string, maxNodes int) (n *Node, oldNkey string, err error) {
	err = pgx.BeginFunc(ctx, s.q(ctx), func(tx pgx.Tx) error {
		var roles []string
		if _, err := tx.Exec(ctx, `LOCK TABLE nodes IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `UPDATE join_tokens SET used_at=now() WHERE hash=$1 AND used_at IS NULL AND expires_at>now() RETURNING roles`,
			hash).Scan(&roles); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrInvalidJoinToken
			}
			return err
		}
		// The name is checked only after a valid token, so a bad token cannot probe node names.
		var old *string
		if err := tx.QueryRow(ctx, `SELECT nkey FROM nodes WHERE name=$1`, name).Scan(&old); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if old != nil {
			if strings.HasPrefix(*old, internalNkeyPrefix) {
				return ErrNodeNameReserved // rollback un-consumes the token
			}
			oldNkey = *old
		}
		var err error
		n, err = scanNode(tx.QueryRow(ctx, `INSERT INTO nodes (name, roles, nkey, status, last_seen_at) VALUES ($1,$2,$3,'online',now())
			ON CONFLICT (name) DO UPDATE SET roles=EXCLUDED.roles, nkey=EXCLUDED.nkey, last_seen_at=now()
			RETURNING `+nodeCols, name, roles, nkey))
		if err != nil {
			return err
		}
		// Remember which node the token enrolled (an SSH install waits on it).
		if _, err := tx.Exec(ctx, `UPDATE join_tokens SET node_id=$2 WHERE hash=$1`, hash, n.ID); err != nil {
			return err
		}
		n, err = allocNetIndex(ctx, tx, n, maxNodes)
		return err
	})
	return n, oldNkey, err
}

// NodeByNkey resolves a node public key; called on every NATS connect, deliberately uncached.
func (s *Store) NodeByNkey(ctx context.Context, nkey string) (*Node, error) {
	return scanNode(s.q(ctx).QueryRow(ctx, `SELECT `+nodeCols+` FROM nodes WHERE nkey=$1`, nkey))
}

// NodeNkey returns a node's public key, "" when it has none (legacy).
func (s *Store) NodeNkey(ctx context.Context, id string) (string, error) {
	var k *string
	if err := s.q(ctx).QueryRow(ctx, `SELECT nkey FROM nodes WHERE id=$1`, id).Scan(&k); err != nil {
		return "", notFound(err)
	}
	if k == nil {
		return "", nil
	}
	return *k, nil
}

func (s *Store) NodeByID(ctx context.Context, id string) (*Node, error) {
	return scanNode(s.q(ctx).QueryRow(ctx, `SELECT `+nodeCols+` FROM nodes WHERE id=$1`, id))
}

func (s *Store) Nodes(ctx context.Context) ([]Node, error) {
	return queryNodes(ctx, s.q(ctx))
}

func queryNodes(ctx context.Context, q Querier) ([]Node, error) {
	rows, err := q.Query(ctx, `SELECT `+nodeCols+` FROM nodes ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Node, error) {
		n, err := scanNode(r)
		if err != nil {
			return Node{}, err
		}
		return *n, nil
	})
}

func (s *Store) NodeHeartbeat(ctx context.Context, id string, usage proto.NodeUsage) error {
	_, err := s.q(ctx).Exec(ctx, `UPDATE nodes SET usage=$2, last_seen_at=now(),
		status = CASE WHEN status='offline' THEN 'online' ELSE status END WHERE id=$1`, id, usage)
	return err
}

// MarkStaleNodesOffline flags nodes without a heartbeat for longer than d and returns their ids.
func (s *Store) MarkStaleNodesOffline(ctx context.Context, d time.Duration) ([]string, error) {
	rows, err := s.q(ctx).Query(ctx, `UPDATE nodes SET status='offline' WHERE status='online' AND last_seen_at < now() - $1::interval RETURNING id`,
		d.String())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (s *Store) UpdateNodeSettings(ctx context.Context, id, status string, overMem, overCPU float64, reservedMB int, labels map[string]string) error {
	_, err := s.q(ctx).Exec(ctx, `UPDATE nodes SET status=$2, overcommit_memory=$3, overcommit_cpu=$4, reserved_mb=$5, labels=$6 WHERE id=$1`,
		id, status, overMem, overCPU, reservedMB, labels)
	return err
}

func (s *Store) DeleteNode(ctx context.Context, id string) error {
	_, err := s.q(ctx).Exec(ctx, `DELETE FROM nodes WHERE id=$1`, id)
	return err
}

// Instances.

type Instance struct {
	ID               string    `json:"id"`
	ServiceID        string    `json:"service_id"`
	DeploymentID     *string   `json:"deployment_id"`
	NodeID           string    `json:"node_id"`
	ContainerID      string    `json:"container_id"`
	IP               string    `json:"ip"`
	Port             int       `json:"port"`
	Status           string    `json:"status"`
	MemoryRequestMB  int       `json:"memory_request_mb"`
	CPURequestMillis int       `json:"cpu_request_millis"`
	MemoryUsageMB    int       `json:"memory_usage_mb"`
	MemoryPeakMB     int       `json:"memory_peak_mb"`
	CPUUsageMillis   int       `json:"cpu_usage_millis"`
	Restarts         int       `json:"restarts"`
	ImageDigest      string    `json:"image_digest"` // platform manifest digest the agent reported; '' = not reported
	NetRxBytes       int64     `json:"net_rx_bytes"`
	NetTxBytes       int64     `json:"net_tx_bytes"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

const instanceCols = `id, service_id, deployment_id, node_id, container_id, ip, port, status, memory_request_mb, cpu_request_millis, memory_usage_mb, memory_peak_mb, cpu_usage_millis, restarts, image_digest, net_rx_bytes, net_tx_bytes, created_at, updated_at`

func scanInstance(row pgx.Row) (*Instance, error) {
	var i Instance
	err := row.Scan(&i.ID, &i.ServiceID, &i.DeploymentID, &i.NodeID, &i.ContainerID, &i.IP, &i.Port, &i.Status, &i.MemoryRequestMB,
		&i.CPURequestMillis, &i.MemoryUsageMB, &i.MemoryPeakMB, &i.CPUUsageMillis, &i.Restarts, &i.ImageDigest, &i.NetRxBytes, &i.NetTxBytes, &i.CreatedAt, &i.UpdatedAt)
	if err != nil {
		return nil, notFound(err)
	}
	return &i, nil
}

func collectInstances(rows pgx.Rows, err error) ([]Instance, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Instance, error) {
		i, err := scanInstance(r)
		if err != nil {
			return Instance{}, err
		}
		return *i, nil
	})
}

func (s *Store) CreateInstance(ctx context.Context, i *Instance) (*Instance, error) {
	return insertInstance(ctx, s.q(ctx), i)
}

func insertInstance(ctx context.Context, q Querier, i *Instance) (*Instance, error) {
	return scanInstance(q.QueryRow(ctx, `INSERT INTO instances (service_id, deployment_id, node_id, container_id, port, status, memory_request_mb, cpu_request_millis)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING `+instanceCols,
		i.ServiceID, i.DeploymentID, i.NodeID, i.ContainerID, i.Port, i.Status, i.MemoryRequestMB, i.CPURequestMillis))
}

func (s *Store) InstanceByID(ctx context.Context, id string) (*Instance, error) {
	return scanInstance(s.q(ctx).QueryRow(ctx, `SELECT `+instanceCols+` FROM instances WHERE id=$1`, id))
}

func (s *Store) SetInstanceRunning(ctx context.Context, id, ip string) error {
	_, err := s.q(ctx).Exec(ctx, `UPDATE instances SET status='running', ip=$2, updated_at=now() WHERE id=$1`, id, ip)
	return err
}

func (s *Store) SetInstanceStatus(ctx context.Context, id, status string) error {
	_, err := s.q(ctx).Exec(ctx, `UPDATE instances SET status=$2, updated_at=now() WHERE id=$1`, id, status)
	return err
}

func (s *Store) DeleteInstance(ctx context.Context, id string) error {
	_, err := s.q(ctx).Exec(ctx, `DELETE FROM instances WHERE id=$1`, id)
	return err
}

func (s *Store) InstancesForService(ctx context.Context, serviceID string) ([]Instance, error) {
	rows, err := s.q(ctx).Query(ctx, `SELECT `+instanceCols+` FROM instances WHERE service_id=$1 ORDER BY created_at`, serviceID)
	return collectInstances(rows, err)
}

func (s *Store) InstancesForNode(ctx context.Context, nodeID string) ([]Instance, error) {
	rows, err := s.q(ctx).Query(ctx, `SELECT `+instanceCols+` FROM instances WHERE node_id=$1`, nodeID)
	return collectInstances(rows, err)
}

func (s *Store) AllInstances(ctx context.Context) ([]Instance, error) {
	rows, err := s.q(ctx).Query(ctx, `SELECT `+instanceCols+` FROM instances ORDER BY created_at`)
	return collectInstances(rows, err)
}

// ApplyContainerStatus records live stats reported by an agent heartbeat. A 'lost' instance
// (its node went offline) comes back as running|failed when the node reports its container again.
func (s *Store) ApplyContainerStatus(ctx context.Context, nodeID string, c proto.ContainerStatus) error {
	status := "running"
	if !c.Running {
		status = "failed"
	}
	_, err := s.q(ctx).Exec(ctx, `UPDATE instances SET memory_usage_mb=$3, memory_peak_mb=GREATEST(memory_peak_mb, $3), cpu_usage_millis=$4,
		restarts=$5, ip=CASE WHEN $6<>'' THEN $6 ELSE ip END, image_digest=CASE WHEN $8<>'' THEN $8 ELSE image_digest END,
		status = CASE WHEN status IN ('running','failed','lost') THEN $7 ELSE status END, updated_at=now(),
		net_rx_bytes=$9, net_tx_bytes=$10
		WHERE node_id=$1 AND container_id=$2`, nodeID, c.ContainerID, c.MemoryMB, c.CPUMillis, c.Restarts, c.IP, status, c.ImageDigest, int64(c.NetRxBytes), int64(c.NetTxBytes))
	return err
}

// NodeCommitted sums resource requests of live instances and running jobs per node.
func (s *Store) NodeCommitted(ctx context.Context) (map[string][2]int, error) {
	return nodeCommitted(ctx, s.q(ctx))
}

func nodeCommitted(ctx context.Context, q Querier) (map[string][2]int, error) {
	rows, err := q.Query(ctx, `SELECT node_id, COALESCE(sum(mem),0), COALESCE(sum(cpu),0) FROM (
		SELECT node_id, memory_request_mb mem, cpu_request_millis cpu FROM instances WHERE status IN ('starting','running')
		UNION ALL
		SELECT j.node_id, (sv.spec->'resources'->>'memory_request_mb')::int, (sv.spec->'resources'->>'cpu_request_millis')::int
		FROM job_runs j JOIN services sv ON sv.id=j.service_id
		WHERE j.status='running' AND j.node_id IS NOT NULL AND j.started_at > now() - interval '1 day') x GROUP BY node_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][2]int{}
	for rows.Next() {
		var id string
		var mem, cpu int
		if err := rows.Scan(&id, &mem, &cpu); err != nil {
			return nil, err
		}
		out[id] = [2]int{mem, cpu}
	}
	return out, rows.Err()
}

// PlaceInstance picks a node and records the instance under one advisory lock, so concurrent
// placements see each other's reservations instead of all fitting into the same free space.
// pick gets the nodes and committed resources as read inside the lock.
func (s *Store) PlaceInstance(ctx context.Context, inst *Instance, pick func(nodes []Node, committed map[string][2]int) (*Node, error)) (*Instance, *Node, error) {
	tx, err := s.q(ctx).Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('placement'))`); err != nil {
		return nil, nil, err
	}
	nodes, err := queryNodes(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	committed, err := nodeCommitted(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	node, err := pick(nodes, committed)
	if err != nil {
		return nil, nil, err
	}
	inst.NodeID = node.ID
	out, err := insertInstance(ctx, tx, inst)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, err
	}
	return out, node, nil
}

// ServiceAccessEpochs is the access epoch (see migration 037) of the team of every service with a role.
func (s *Store) ServiceAccessEpochs(ctx context.Context, role string) (map[string]int64, error) {
	rows, err := s.q(ctx).Query(ctx, `SELECT sv.id::text, t.access_epoch FROM services sv
		JOIN projects p ON p.id=sv.project_id JOIN teams t ON t.id=p.team_id WHERE sv.spec->>'role'=$1`, role)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var epoch int64
		if err := rows.Scan(&id, &epoch); err != nil {
			return nil, err
		}
		out[id] = epoch
	}
	return out, rows.Err()
}

// KnownServices returns which of ids are services.
func (s *Store) KnownServices(ctx context.Context, ids []string) (map[string]bool, error) {
	rows, err := s.q(ctx).Query(ctx, `SELECT id::text FROM services WHERE id::text = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}
