// Package store keeps what the control service knows in one SQLite file:
// the clusters, with the hash of each join token and what each reported of
// itself, and the cluster of each sandbox, snapshot, pool and volume.
//
// Every write converges: done twice, or after a crash half-way, it leaves
// the same rows as done once.
package store

import (
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"boxfork/internal/join"
)

// Kind is a type of object that lives in one cluster.
type Kind string

const (
	Sandbox  Kind = "sandbox"
	Snapshot Kind = "snapshot"
	Pool     Kind = "pool"
	// Volume rows are keyed by the volume's name. Unlike the others, one
	// name can be in more than one cluster: a default volume of the daemons
	// is in each.
	Volume Kind = "volume"
)

const schema = `
CREATE TABLE IF NOT EXISTS clusters (
	name       TEXT PRIMARY KEY,
	token_hash BLOB NOT NULL,
	-- The labels the cluster may report, as JSON; NULL lets it report any.
	permitted  TEXT,
	labels     TEXT NOT NULL DEFAULT '{}',
	gpus       TEXT NOT NULL DEFAULT '[]',
	version    TEXT NOT NULL DEFAULT '',
	last_seen  INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS objects (
	kind    TEXT NOT NULL,
	id      TEXT NOT NULL,
	cluster TEXT NOT NULL REFERENCES clusters(name) ON DELETE CASCADE,
	seen_at INTEGER NOT NULL,
	PRIMARY KEY (kind, id, cluster)
);
CREATE INDEX IF NOT EXISTS objects_of_cluster ON objects (cluster, kind);
`

// Store is the control service's SQLite file.
type Store struct{ db *sql.DB }

// Open opens the file, and makes it and its tables if they do not exist.
func Open(path string) (*Store, error) {
	q := url.Values{"_pragma": {"foreign_keys(1)", "journal_mode(WAL)", "busy_timeout(10000)", "synchronous(NORMAL)"}}
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	// One connection: the writes of one process wait in line here, not in
	// SQLite. A second process, such as boxfork-control token, waits for
	// the lock with the busy timeout.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func hash(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// SetToken records the join token of a cluster, adding the cluster if it is
// new. The file keeps only the token's hash. labels, if not nil, are the
// only labels the cluster may report in its Hello; nil lets it report any.
// A new token replaces the old one and its labels; what the cluster
// reported stays.
func (s *Store) SetToken(cluster, token string, labels map[string]string) error {
	if err := (join.Hello{Cluster: cluster, Labels: labels}).Check(); err != nil {
		return err
	}
	var permitted *string
	if labels != nil {
		raw, err := json.Marshal(labels)
		if err != nil {
			return err
		}
		permitted = new(string(raw))
	}
	_, err := s.db.Exec(`INSERT INTO clusters (name, token_hash, permitted) VALUES (?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET token_hash = excluded.token_hash, permitted = excluded.permitted`, cluster, hash(token), permitted)
	return err
}

// Forget removes a cluster and what the file knows of its objects. Its
// daemon can no longer join. It reports whether the cluster was there.
func (s *Store) Forget(cluster string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM clusters WHERE name = ?`, cluster)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ErrRefused means a join token is not the one of the cluster, or the
// cluster is not known.
var ErrRefused = errors.New("no cluster of that name has that join token; boxfork-control token <name> makes one")

// CheckToken returns ErrRefused unless token is the join token of cluster.
func (s *Store) CheckToken(cluster, token string) error {
	var want []byte
	err := s.db.QueryRow(`SELECT token_hash FROM clusters WHERE name = ?`, cluster).Scan(&want)
	if errors.Is(err, sql.ErrNoRows) {
		// Compared all the same, so that a wrong name takes as long as a
		// wrong token.
		subtle.ConstantTimeCompare(hash(token), hash(""))
		return ErrRefused
	}
	if err != nil {
		return err
	}
	if token == "" || subtle.ConstantTimeCompare(hash(token), want) != 1 {
		return ErrRefused
	}
	return nil
}

// ErrLabels means a daemon reported labels other than those its token
// permits.
var ErrLabels = errors.New("the labels of the daemon are not the labels that boxfork-control token gave the cluster")

// IsToken reports whether sum is the SHA-256 of the join token of the
// cluster. It is false for a cluster the file does not know.
func (s *Store) IsToken(cluster string, sum [32]byte) (bool, error) {
	var want []byte
	err := s.db.QueryRow(`SELECT token_hash FROM clusters WHERE name = ?`, cluster).Scan(&want)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && subtle.ConstantTimeCompare(sum[:], want) == 1, err
}

// Seen records what a cluster reported in its Hello, and when. It returns
// ErrLabels, and records nothing, if the labels are not those the token
// permits.
func (s *Store) Seen(h join.Hello, at time.Time) error {
	var permitted sql.NullString
	err := s.db.QueryRow(`SELECT permitted FROM clusters WHERE name = ?`, h.Cluster).Scan(&permitted)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRefused
	}
	if err != nil {
		return err
	}
	if permitted.Valid {
		var want map[string]string
		if err := json.Unmarshal([]byte(permitted.String), &want); err != nil {
			return err
		}
		if !maps.Equal(want, nonNil(h.Labels)) {
			return fmt.Errorf("%w: it reported %s; the token permits %s", ErrLabels, labelList(h.Labels), labelList(want))
		}
	}
	labels, err := json.Marshal(nonNil(h.Labels))
	if err != nil {
		return err
	}
	gpus, err := json.Marshal(h.GPUs)
	if err != nil {
		return err
	}
	res, err := s.db.Exec(`UPDATE clusters SET labels = ?, gpus = ?, version = ?, last_seen = ? WHERE name = ?`,
		string(labels), string(gpus), h.Version, at.UnixMilli(), h.Cluster)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrRefused
	}
	return nil
}

// labelList writes labels as k=v, k=v in the order of the keys.
func labelList(m map[string]string) string {
	if len(m) == 0 {
		return "no labels"
	}
	var out []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, k+"="+m[k])
	}
	return strings.Join(out, ", ")
}

func nonNil(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

// Cluster is a cluster as the file knows it.
type Cluster struct {
	Name   string
	Labels map[string]string
	// GPUs and Version are from the cluster's last Hello.
	GPUs    []join.GPU
	Version string
	// LastSeen is when its last tunnel opened; zero if it never joined.
	LastSeen time.Time
	// Sandboxes counts the sandboxes the file puts in it.
	Sandboxes int
}

// Clusters returns all clusters, in the order of their names.
func (s *Store) Clusters() ([]Cluster, error) {
	rows, err := s.db.Query(`SELECT c.name, c.labels, c.gpus, c.version, c.last_seen,
		(SELECT count(*) FROM objects o WHERE o.cluster = c.name AND o.kind = 'sandbox')
		FROM clusters c ORDER BY c.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Cluster
	for rows.Next() {
		var c Cluster
		var labels, gpus string
		var seen int64
		if err := rows.Scan(&c.Name, &labels, &gpus, &c.Version, &seen, &c.Sandboxes); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(labels), &c.Labels); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(gpus), &c.GPUs); err != nil {
			return nil, err
		}
		if seen > 0 {
			c.LastSeen = time.UnixMilli(seen)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ErrClaimed means another cluster has the object. For every kind but
// Volume, an id is in one cluster only, the first that had it: a cluster
// that names the id of another's object, in a list or in an answer, does
// not get the calls for it.
var ErrClaimed = errors.New("another cluster has an object with that id")

// owner returns the cluster other than cluster that has the object, if any.
func owner(tx *sql.Tx, kind Kind, id, cluster string) (string, error) {
	if kind == Volume {
		return "", nil
	}
	var other string
	err := tx.QueryRow(`SELECT cluster FROM objects WHERE kind = ? AND id = ? AND cluster <> ? LIMIT 1`, kind, id, cluster).Scan(&other)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return other, err
}

func upsert(tx *sql.Tx, kind Kind, id, cluster string, at int64) error {
	_, err := tx.Exec(`INSERT INTO objects (kind, id, cluster, seen_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (kind, id, cluster) DO UPDATE SET seen_at = excluded.seen_at`, kind, id, cluster, at)
	return err
}

// Put records that the object is in the cluster. It returns ErrClaimed if
// another cluster has it.
func (s *Store) Put(kind Kind, id, cluster string, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	other, err := owner(tx, kind, id, cluster)
	if err != nil {
		return err
	}
	if other != "" {
		return fmt.Errorf("%w: the %s %s is in the cluster %s, not in %s", ErrClaimed, kind, id, other, cluster)
	}
	if err := upsert(tx, kind, id, cluster, at.UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

// Owners returns the clusters the object is in, the one that showed it
// last first. None means the file does not know the object.
func (s *Store) Owners(kind Kind, id string) ([]string, error) {
	rows, err := s.db.Query(`SELECT cluster FROM objects WHERE kind = ? AND id = ? ORDER BY seen_at DESC, cluster`, kind, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Drop forgets that the object is in the cluster.
func (s *Store) Drop(kind Kind, id, cluster string) error {
	_, err := s.db.Exec(`DELETE FROM objects WHERE kind = ? AND id = ? AND cluster = ?`, kind, id, cluster)
	return err
}

// Reconcile makes the file agree with a full list of the objects of one
// kind that a cluster gave: it records each of ids, and forgets the others
// of that cluster that were recorded before the list was asked for. One
// recorded since, by a create the list did not see yet, stays. It returns
// the ids of the list that another cluster has, which it did not record.
func (s *Store) Reconcile(kind Kind, cluster string, ids []string, asked time.Time) (claimed []string, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	for _, id := range ids {
		other, err := owner(tx, kind, id, cluster)
		if err != nil {
			return nil, err
		}
		if other != "" {
			claimed = append(claimed, id)
			continue
		}
		if err := upsert(tx, kind, id, cluster, now); err != nil {
			return nil, err
		}
	}
	args := []any{kind, cluster, asked.UnixMilli()}
	notIn := ""
	if len(ids) > 0 {
		notIn = " AND id NOT IN (" + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + ")"
		for _, id := range ids {
			args = append(args, id)
		}
	}
	if _, err := tx.Exec(`DELETE FROM objects WHERE kind = ? AND cluster = ? AND seen_at < ?`+notIn, args...); err != nil {
		return nil, err
	}
	return claimed, tx.Commit()
}
