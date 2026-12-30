package probe

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
	"github.com/MaterializeInc/self-managed-preflight/internal/stats"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type DBStep struct {
	TargetRate     float64       `json:"targetRate"`
	AchievedRate   float64       `json:"achievedRate"`
	Seconds        float64       `json:"seconds"`
	Latency        stats.Summary `json:"latency"`
	WorstMinuteP99 float64       `json:"worstMinuteP99Ms"`
	Errors         uint64        `json:"errors"`
	FirstError     string        `json:"firstError,omitempty"`
	Connections    int           `json:"connections"`
	Complete       bool          `json:"complete"`
	Capped         bool          `json:"capped"` // stopped at the limit on written data
}

// Within reports whether the step stayed inside h.
func (s DBStep) Within(h Hold) bool {
	return s.Complete && s.Errors == 0 && s.AchievedRate >= s.TargetRate*h.Achieved &&
		s.Latency.P50 <= h.P50Ms && s.Latency.P99 <= h.P99Ms && s.Latency.Max <= h.MaxMs
}

type DBResult struct {
	Reach          Reach  `json:"reach"`
	SSLMode        string `json:"sslMode"`
	Version        int    `json:"version"`
	VersionText    string `json:"versionText"`
	IsStandby      bool   `json:"isStandby"`
	MaxConnections int    `json:"maxConnections"`
	Reserved       int    `json:"reserved"`
	OtherConns     int    `json:"otherConns"`
	// Limits set on this user and this database, or -1 for none, with the
	// sessions that already count towards them.
	UserLimit      int           `json:"userLimit"`
	UserConns      int           `json:"userConns"`
	DatabaseLimit  int           `json:"databaseLimit"`
	DatabaseConns  int           `json:"databaseConns"`
	Fsync          string        `json:"fsync"`
	SyncCommit     string        `json:"syncCommit"`
	OtherDatabases []string      `json:"otherDatabases"`
	OtherUsers     []string      `json:"otherUsers"`
	Existing       []string      `json:"existing"`
	CanCreate      bool          `json:"canCreate"`
	CreateError    string        `json:"createError,omitempty"`
	RTT            stats.Summary `json:"rtt"`
	Steps          []DBStep      `json:"steps"`
	WALBytes       int64         `json:"walBytes"` // write-ahead log during the test, by anyone
	Error          string        `json:"error,omitempty"`
	CleanupError   string        `json:"cleanupError,omitempty"`
}

// Free is how many more connections this user can open to this database.
func (r *DBResult) Free() int {
	free := r.MaxConnections - r.Reserved - r.OtherConns
	if r.UserLimit >= 0 {
		free = min(free, r.UserLimit-r.UserConns)
	}
	if r.DatabaseLimit >= 0 {
		free = min(free, r.DatabaseLimit-r.DatabaseConns)
	}
	return free
}

// dbConfig parses the URL and applies the CA bundle.
func dbConfig(s *Secrets) (*pgx.ConnConfig, string, error) {
	u, err := url.Parse(s.MetadataURL)
	if err != nil {
		return nil, "", errors.New("the metadata database URL cannot be parsed; check that special characters in the password are URL-encoded")
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return nil, "", errors.New("the metadata database URL must start with postgres://")
	}
	if u.Hostname() == "" || u.User == nil || strings.Trim(u.Path, "/") == "" {
		return nil, "", errors.New("the metadata database URL needs a user, a host and a database name")
	}
	q := u.Query()
	mode := q.Get("sslmode")
	if mode == "" {
		mode = "prefer"
	}
	if strings.HasPrefix(mode, "verify-") && len(s.CABundle) > 0 && q.Get("sslrootcert") == "" {
		// The driver reads one root file, so give it the system roots as well.
		f, err := os.CreateTemp("", "roots-*.pem")
		if err != nil {
			return nil, mode, err
		}
		defer os.Remove(f.Name())
		for _, p := range []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt"} {
			if b, err := os.ReadFile(p); err == nil {
				f.Write(b)
				f.WriteString("\n")
				break
			}
		}
		f.Write(s.CABundle)
		f.Close()
		q.Set("sslrootcert", f.Name())
		u.RawQuery = q.Encode()
	}
	cfg, err := pgx.ParseConfig(u.String())
	if err != nil {
		return nil, mode, errors.New("the metadata database URL is not valid: check sslmode, port and any extra options")
	}
	cfg.ConnectTimeout = 15 * time.Second
	cfg.RuntimeParams["application_name"] = "mz-preflight"
	return cfg, mode, nil
}

// ReachDB checks name lookup, TCP, TLS and login, in that order.
func ReachDB(ctx context.Context, s *Secrets) (Reach, string) {
	r := Reach{}
	cfg, mode, err := dbConfig(s)
	if err != nil {
		r.fail("url", err)
		return r, mode
	}
	r.Host, r.Port = cfg.Host, fmt.Sprint(cfg.Port)
	c, stage, err := dial(r.Host, r.Port)
	if err != nil {
		r.fail(stage, err)
		return r, mode
	}
	c.Close()
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		r.fail(dbStage(err), err)
		return r, mode
	}
	defer conn.Close(ctx)
	if tc, ok := conn.PgConn().Conn().(*tls.Conn); ok {
		cs := tc.ConnectionState()
		r.cert(&cs)
		r.Verified = strings.HasPrefix(mode, "verify-")
	}
	r.OK = true
	return r, mode
}

func dbStage(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return "login"
	}
	var ue x509.UnknownAuthorityError
	var he x509.HostnameError
	var ie x509.CertificateInvalidError
	t := err.Error()
	if errors.As(err, &ue) || errors.As(err, &he) || errors.As(err, &ie) || strings.Contains(t, "tls") || strings.Contains(t, "TLS") {
		return "tls"
	}
	return "login"
}

func names(ctx context.Context, c *pgx.Conn, q string, args ...any) ([]string, error) {
	rows, err := c.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// RunDB collects the facts and, unless loadOnly facts are wanted, runs the
// commit test inside a scratch schema that is dropped afterwards.
func RunDB(ctx context.Context, s *Secrets, spec Spec, logf func(string, ...any)) (res DBResult) {
	res.Reach, res.SSLMode = ReachDB(ctx, s)
	if !res.Reach.OK {
		return
	}
	cfg, _, err := dbConfig(s)
	if err == nil {
		var c *pgx.Conn
		if c, err = pgx.ConnectConfig(ctx, cfg); err == nil {
			defer c.Close(context.Background())
			err = res.facts(ctx, c)
		}
	}
	if err != nil {
		res.Error = err.Error()
		return
	}
	if res.IsStandby {
		res.CreateError = "the database is a read-only standby"
		return
	}
	res.load(ctx, cfg, spec, logf)
	return
}

// sessions picks out client sessions. PostgreSQL hides the kind of a session
// that belongs to another user, unless this one has pg_read_all_stats. It does
// show the user and database, which background processes lack. The few others
// that have both, such as replication workers, are counted too, so that a doubt
// makes the result look worse and never better.
const sessions = `(SELECT * FROM pg_stat_activity WHERE pid <> pg_backend_pid() AND
	(backend_type = 'client backend' OR backend_type IS NULL AND usesysid IS NOT NULL AND datid IS NOT NULL)) s`

func (r *DBResult) facts(ctx context.Context, c *pgx.Conn) error {
	err := c.QueryRow(ctx, `SELECT current_setting('server_version_num')::int, current_setting('server_version'),
		pg_is_in_recovery(), current_setting('max_connections')::int,
		current_setting('superuser_reserved_connections')::int + coalesce(current_setting('reserved_connections', true), '0')::int,
		current_setting('fsync'), current_setting('synchronous_commit'),
		(SELECT count(*) FROM `+sessions+`)::int,
		(SELECT count(*) FROM `+sessions+` WHERE usename = current_user)::int,
		(SELECT count(*) FROM `+sessions+` WHERE datname = current_database())::int,
		(SELECT CASE WHEN rolsuper THEN -1 ELSE rolconnlimit END FROM pg_roles WHERE rolname = current_user),
		(SELECT CASE WHEN (SELECT rolsuper FROM pg_roles WHERE rolname = current_user) THEN -1 ELSE datconnlimit END
			FROM pg_database WHERE datname = current_database())`).
		Scan(&r.Version, &r.VersionText, &r.IsStandby, &r.MaxConnections, &r.Reserved, &r.Fsync, &r.SyncCommit,
			&r.OtherConns, &r.UserConns, &r.DatabaseConns, &r.UserLimit, &r.DatabaseLimit)
	if err != nil {
		return err
	}
	if r.OtherDatabases, err = names(ctx, c, `SELECT datname::text FROM pg_database WHERE NOT datistemplate AND datname <> current_database() ORDER BY 1`); err != nil {
		return err
	}
	if r.OtherUsers, err = names(ctx, c, `SELECT DISTINCT usename::text FROM `+sessions+` WHERE usename <> current_user ORDER BY 1`); err != nil {
		return err
	}
	if r.Existing, err = names(ctx, c, `SELECT nspname::text FROM pg_namespace WHERE nspname IN ('consensus','tsoracle','storage','adapter') ORDER BY 1`); err != nil {
		return err
	}
	h := &stats.Hist{}
	for i := 0; i < 500 && ctx.Err() == nil; i++ {
		t := time.Now()
		if err := c.Ping(ctx); err != nil {
			return err
		}
		h.Add(time.Since(t))
		time.Sleep(2 * time.Millisecond)
	}
	r.RTT = h.Summary()
	return ctx.Err()
}

// The statements below match how Materialize stores its metadata: a
// compare-and-set insert and an occasional prefix delete.
const casSQL = `WITH expected_row AS (
	SELECT sequence_number FROM %[1]s.consensus WHERE shard = $1 AND sequence_number = $4 FOR KEY SHARE)
	INSERT INTO %[1]s.consensus (shard, sequence_number, data) SELECT $1, $2, $3 FROM expected_row`

const truncateSQL = `DELETE FROM %[1]s.consensus WHERE shard = $1 AND sequence_number < $2 AND
	EXISTS (SELECT 1 FROM %[1]s.consensus WHERE shard = $1 AND sequence_number >= $2)`

const truncateEvery = 20

func (r *DBResult) load(ctx context.Context, cfg *pgx.ConnConfig, spec Spec, logf func(string, ...any)) {
	schema := SchemaPrefix + strings.ReplaceAll(spec.RunID, "-", "_")
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		r.CreateError = err.Error()
		return
	}
	defer c.Close(context.Background())
	// No IF NOT EXISTS: the run must own the schema it later drops.
	if _, err := c.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		r.CreateError = err.Error()
		return
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		dc, err := pgx.ConnectConfig(cctx, cfg)
		if err == nil {
			_, err = dc.Exec(cctx, "DROP SCHEMA "+schema+" CASCADE")
			dc.Close(cctx)
		}
		if err != nil {
			r.CleanupError = fmt.Sprintf("schema %s could not be dropped: %v", schema, err)
		}
	}()
	if _, err := c.Exec(ctx, fmt.Sprintf(`CREATE TABLE %s.consensus (shard text NOT NULL, sequence_number bigint NOT NULL,
		data bytea NOT NULL, PRIMARY KEY (shard, sequence_number))`, schema)); err != nil {
		r.CreateError = err.Error()
		return
	}
	r.CanCreate = true

	conns := min(spec.DBRun.Connections, max(1, r.Free()-5))
	l := &loader{cfg: cfg, schema: schema, run: spec.DBRun, conns: conns}
	l.written = walMeter(ctx, c, spec.DBRun.PayloadBytes, &l.commits)
	defer func() { r.WALBytes = l.last.Load() }()
	topRate := spec.DBRate * max(1, spec.DBMultiple)
	if err := l.prepare(ctx, c, max(int(topRate), 2*conns)); err != nil {
		r.Error = err.Error()
		return
	}
	step := func(rate float64, secs int) DBStep {
		logf("database: %.0f commits per second for %d seconds", rate, secs)
		st := l.step(ctx, rate, time.Duration(secs)*time.Second)
		logf("database: reached %.0f per second, p50 %.1f ms, p99 %.1f ms, worst %.0f ms", st.AchievedRate, st.Latency.P50, st.Latency.P99, st.Latency.Max)
		r.Steps = append(r.Steps, st)
		return st
	}
	first := step(spec.DBRate, spec.DBRun.DurationSeconds)
	if ctx.Err() != nil {
		return
	}
	if first.Capped {
		return
	}
	if first.Within(spec.DBHold) {
		if spec.DBMultiple > 1 {
			step(topRate, spec.DBRun.RampSeconds)
		}
		return
	}
	// Find what the database does support, so the answer is useful.
	for f := 0.5; f >= 0.1 && ctx.Err() == nil; f /= 2 {
		if st := step(spec.DBRate*f, spec.DBRun.RampSeconds); st.Within(spec.DBHold) || st.Capped {
			return
		}
	}
}

type loader struct {
	cfg    *pgx.ConnConfig
	schema string
	run    config.DBRun
	conns  int
	free   chan *shard

	written func(context.Context) int64 // log written since the test began
	last    atomic.Int64
	commits atomic.Int64
}

// walPerCommit is the log one commit takes besides its data.
const walPerCommit = 400

// EstimateDBWrite is how much write-ahead log the database test will cause.
func EstimateDBWrite(rate, multiple float64, run config.DBRun) float64 {
	commits := rate*float64(run.DurationSeconds) + rate*multiple*float64(run.RampSeconds)
	return min(commits*float64(run.PayloadBytes+walPerCommit), run.MaxWriteGiB*(1<<30))
}

// walMeter measures how far the write-ahead log has moved. Other users of the
// server add to it, which can only stop the test sooner. Where the position
// cannot be read, it is worked out from the number of commits.
func walMeter(ctx context.Context, c *pgx.Conn, payload int, commits *atomic.Int64) func(context.Context) int64 {
	pos := func(ctx context.Context) (n int64, err error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		err = c.QueryRow(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), '0/0')::bigint`).Scan(&n)
		return
	}
	start, err := pos(ctx)
	broken := err != nil
	return func(ctx context.Context) int64 {
		if !broken {
			now, err := pos(ctx)
			if err == nil {
				return now - start
			}
			broken = ctx.Err() == nil
		}
		return commits.Load() * int64(payload+walPerCommit)
	}
}

type shard struct {
	name string
	seq  int64
}

func (l *loader) prepare(ctx context.Context, c *pgx.Conn, n int) error {
	if _, err := c.Exec(ctx, fmt.Sprintf(`INSERT INTO %s.consensus SELECT 's-' || lpad(i::text, 32, '0'), 0, '\x00' FROM generate_series(1, $1::int) i`, l.schema), n); err != nil {
		return err
	}
	l.free = make(chan *shard, n)
	for i := 1; i <= n; i++ {
		l.free <- &shard{name: fmt.Sprintf("s-%032d", i)}
	}
	return nil
}

func (l *loader) connect(ctx context.Context) (*pgx.Conn, error) {
	cfg := l.cfg.Copy()
	cfg.RuntimeParams["default_transaction_isolation"] = l.run.Isolation
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if _, err = c.Prepare(ctx, "cas", fmt.Sprintf(casSQL, l.schema)); err == nil {
		_, err = c.Prepare(ctx, "truncate", fmt.Sprintf(truncateSQL, l.schema))
	}
	if err != nil {
		c.Close(ctx)
		return nil, err
	}
	return c, nil
}

// step offers commits at a fixed rate and records how long each one takes.
func (l *loader) step(ctx context.Context, rate float64, d time.Duration) DBStep {
	st := DBStep{TargetRate: rate, Connections: l.conns}
	total := &stats.Hist{}
	var minutes []*stats.Hist
	for i := time.Duration(0); i <= d/time.Minute+1; i++ {
		minutes = append(minutes, &stats.Hist{})
	}
	var done, errs atomic.Uint64
	var firstErr sync.Once
	note := func(err error) {
		if ctx.Err() != nil {
			return
		}
		errs.Add(1)
		firstErr.Do(func() { st.FirstError = err.Error() })
	}
	tokens := make(chan struct{}, int(rate)+l.conns)
	payload := make([]byte, 1<<20+l.run.PayloadBytes)
	rand.Read(payload)

	ready := make(chan bool, l.conns)
	start := make(chan struct{})
	var t0 time.Time
	var wg sync.WaitGroup
	for w := 0; w < l.conns; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			c, err := l.connect(ctx)
			if err != nil {
				note(err)
			}
			ready <- true
			<-start
			defer func() {
				if c != nil {
					c.Close(context.Background())
				}
			}()
			off := w * 4099
			for range tokens {
				if c == nil || c.IsClosed() {
					if c, err = l.connect(ctx); err != nil {
						c = nil
						note(err)
						time.Sleep(100 * time.Millisecond)
						continue
					}
				}
				sh := <-l.free
				off = (off + 1031) % (1 << 20)
				ectx, cancel := context.WithTimeout(ctx, 60*time.Second)
				t := time.Now()
				tag, err := c.Exec(ectx, "cas", sh.name, sh.seq+1, payload[off:off+l.run.PayloadBytes], sh.seq)
				el := time.Since(t)
				if ctx.Err() == nil {
					total.Add(el)
					minutes[min(int(time.Since(t0)/time.Minute), len(minutes)-1)].Add(el)
				}
				switch {
				case err != nil:
					note(err)
					// The commit may or may not have landed; ask the database.
					l.resync(ctx, &c, sh)
				case tag.RowsAffected() != 1:
					note(errors.New("a compare-and-set did not apply although nothing else writes to the table"))
				default:
					sh.seq++
					done.Add(1)
					l.commits.Add(1)
					if sh.seq%truncateEvery == 0 {
						if _, err := c.Exec(ectx, "truncate", sh.name, sh.seq); err != nil {
							note(err)
						}
					}
				}
				cancel()
				l.free <- sh
			}
		}(w)
	}
	for w := 0; w < l.conns; w++ {
		<-ready
	}
	t0 = time.Now()
	close(start)
	var capped atomic.Bool
	mctx, stopMeter := context.WithCancel(ctx)
	metered := make(chan struct{})
	go func() {
		defer close(metered)
		for {
			// The connection is used by nobody else until this goroutine ends.
			w := l.written(ctx)
			l.last.Store(w)
			if float64(w) >= l.run.MaxWriteGiB*(1<<30) {
				capped.Store(true)
				return
			}
			select {
			case <-mctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	}()
	tick := time.NewTicker(time.Millisecond)
	sent := 0.0
	for ctx.Err() == nil && time.Since(t0) < d && !capped.Load() {
		<-tick.C
		for due := time.Since(t0).Seconds() * rate; sent < due; sent++ {
			select {
			case tokens <- struct{}{}:
			default: // the database is a full second behind; this shows as a missed rate
			}
		}
	}
	tick.Stop()
	secs := time.Since(t0).Seconds()
	st.AchievedRate = float64(done.Load()) / secs
	close(tokens)
	for range tokens { // do not work through the backlog
	}
	wg.Wait()
	stopMeter()
	<-metered
	st.Capped = capped.Load()
	st.Seconds, st.Latency, st.Errors = secs, total.Summary(), errs.Load()
	st.Complete = ctx.Err() == nil
	for _, m := range minutes {
		if m.Count() > uint64(rate) { // skip a last sliver of a minute
			st.WorstMinuteP99 = max(st.WorstMinuteP99, m.Quantile(.99))
		}
	}
	return st
}

func (l *loader) resync(ctx context.Context, c **pgx.Conn, sh *shard) {
	if (*c).IsClosed() {
		n, err := l.connect(ctx)
		if err != nil {
			return
		}
		*c = n
	}
	(*c).QueryRow(ctx, "SELECT max(sequence_number) FROM "+l.schema+".consensus WHERE shard = $1", sh.name).Scan(&sh.seq)
}

// CleanDB drops scratch schemas left by earlier runs that were killed.
func CleanDB(ctx context.Context, s *Secrets) ([]string, error) {
	cfg, _, err := dbConfig(s)
	if err != nil {
		return nil, err
	}
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer c.Close(ctx)
	list, err := names(ctx, c, `SELECT nspname::text FROM pg_namespace WHERE starts_with(nspname::text, $1) AND nspowner = current_user::regrole`, SchemaPrefix)
	if err != nil {
		return nil, err
	}
	for i, n := range list {
		if _, err := c.Exec(ctx, "DROP SCHEMA "+pgx.Identifier{n}.Sanitize()+" CASCADE"); err != nil {
			return list[:i], err
		}
	}
	return list, nil
}

// CheckBundle reports how many certificates a CA bundle holds and the
// earliest expiry among them.
func CheckBundle(b []byte) (n int, expiry time.Time, err error) {
	for {
		var blk *pem.Block
		blk, b = pem.Decode(b)
		if blk == nil {
			break
		}
		if blk.Type != "CERTIFICATE" {
			if strings.Contains(blk.Type, "PRIVATE KEY") {
				return n, expiry, errors.New("the CA bundle contains a private key; remove it")
			}
			continue
		}
		c, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return n, expiry, err
		}
		n++
		if expiry.IsZero() || c.NotAfter.Before(expiry) {
			expiry = c.NotAfter
		}
	}
	if n == 0 {
		return 0, expiry, errors.New("the CA bundle holds no PEM certificates")
	}
	return n, expiry, nil
}
