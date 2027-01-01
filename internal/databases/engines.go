// Package databases describes managed database engines: how to run a server,
// create logical databases on a shared server, back up and restore.
package databases

import (
	"crypto/sha256"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thesunbg/paas/internal/model"
)

const (
	Postgres = "postgres"
	MySQL    = "mysql"
	MariaDB  = "mariadb"
	Redis    = "redis"
	Mongo    = "mongo"
)

// Engine describes one database engine.
type Engine struct {
	Name        string `json:"name"`
	Image       string `json:"image"`
	Port        int    `json:"port"`
	DataPath    string `json:"data_path"`
	SharedOK    bool   `json:"shared"`      // supports many logical databases on one server
	DefaultEnv  string `json:"default_env"` // env var name injected into linked services
	MinMemoryMB int    `json:"min_memory_mb"`
	// Versions offered for new databases (newest first) and the default one.
	// Serialised by Catalog (with a status); never as plain names.
	Versions       []Version `json:"-"`
	DefaultVersion string    `json:"default_version"`
}

// Version is one engine version. EOL is the end-of-life date (zero = none announced).
type Version struct {
	Name string
	EOL  time.Time
}

// Version lifecycle states.
const (
	StatusOK     = "ok"
	StatusEnding = "ending"
	StatusEOL    = "eol"
)

// EndingWindow is how long before its EOL date a version is reported as "ending".
const EndingWindow = 180 * 24 * time.Hour

// Status is the lifecycle state of v at now: eol from the EOL date on, ending in the
// EndingWindow before it, ok otherwise (and always ok without an EOL date).
func Status(v Version, now time.Time) string {
	switch {
	case v.EOL.IsZero():
		return StatusOK
	case !now.Before(v.EOL):
		return StatusEOL
	case v.EOL.Sub(now) < EndingWindow:
		return StatusEnding
	}
	return StatusOK
}

func eol(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

// EOL dates: https://endoflife.date, checked 2026-10-20. The redis tag "8" tracks the
// newest cycle, so it has none.
var Engines = map[string]Engine{
	Postgres: {Name: Postgres, Image: "docker.io/library/postgres:17", Port: 5432, DataPath: "/var/lib/postgresql/data", SharedOK: true, DefaultEnv: "DATABASE_URL", MinMemoryMB: 128,
		Versions: []Version{{"18", eol(2030, 11, 14)}, {"17", eol(2029, 11, 8)}, {"16", eol(2028, 11, 9)}, {"15", eol(2027, 11, 11)}, {"14", eol(2026, 11, 12)}}, DefaultVersion: "17"},
	// MySQL 8.4 needs more than MariaDB to initialise its data directory; the floor is unverified
	// on a real node at nano/micro (raise it on OOM).
	MySQL: {Name: MySQL, Image: "docker.io/library/mysql:8.4", Port: 3306, DataPath: "/var/lib/mysql", SharedOK: true, DefaultEnv: "DATABASE_URL", MinMemoryMB: 512,
		Versions: []Version{{"8.4", eol(2032, 4, 30)}}, DefaultVersion: "8.4"},
	MariaDB: {Name: MariaDB, Image: "docker.io/library/mariadb:11", Port: 3306, DataPath: "/var/lib/mysql", SharedOK: true, DefaultEnv: "DATABASE_URL", MinMemoryMB: 192,
		Versions: []Version{{"11.8", eol(2028, 6, 4)}, {"11.4", eol(2029, 5, 29)}, {"10.11", eol(2028, 2, 16)}, {"10.6", eol(2026, 7, 6)}}, DefaultVersion: "11.8"},
	Redis: {Name: Redis, Image: "docker.io/library/redis:7-alpine", Port: 6379, DataPath: "/data", DefaultEnv: "REDIS_URL", MinMemoryMB: 32,
		Versions: []Version{{"8", time.Time{}}, {"7.4", eol(2029, 12, 1)}, {"7.2", eol(2029, 12, 1)}}, DefaultVersion: "7.4"},
	Mongo: {Name: Mongo, Image: "docker.io/library/mongo:7", Port: 27017, DataPath: "/data/db", DefaultEnv: "MONGODB_URL", MinMemoryMB: 256,
		Versions: []Version{{"8.0", eol(2029, 10, 31)}, {"7.0", eol(2027, 8, 31)}, {"6.0", eol(2025, 7, 31)}}, DefaultVersion: "7.0"},
}

// myFamily is what differs between the MySQL-family engines: the binaries in the image, the
// prefix of the image's environment variables, and the server flags. Everything else (SQL,
// ports, paths) is shared, so each function below reads this instead of switching per engine.
type myFamily struct {
	image, client, dump, server, envPrefix string
	serverArgs                             []string // flags only this server understands
	dumpSkipsCertCheck                     bool     // its dump client needs --skip-ssl-verify-server-cert for MySQL sources
	dumpInitCommand                        bool     // its dump client knows --init-command
}

var myFamilies = map[string]myFamily{
	MariaDB: {image: "docker.io/library/mariadb:", client: "mariadb", dump: "mariadb-dump", server: "mariadbd", envPrefix: "MARIADB",
		serverArgs: []string{"--performance-schema=OFF"}, dumpSkipsCertCheck: true},
	// performance_schema stays at the MySQL default: the flag is MariaDB tuning, unverified on 8.4.
	MySQL: {image: "docker.io/library/mysql:", client: "mysql", dump: "mysqldump", server: "mysqld", envPrefix: "MYSQL", dumpInitCommand: true},
}

// cmd is a client invocation: the client binary plus args.
func (f myFamily) cmd(args ...string) []string { return append([]string{f.client}, args...) }

// VersionInfo is a catalog entry as the API shows it.
type VersionInfo struct {
	Name   string `json:"name"`
	EOL    string `json:"eol,omitempty"` // YYYY-MM-DD
	Status string `json:"status"`
}

// Catalog lists the versions of e with their status at now.
func (e Engine) Catalog(now time.Time) []VersionInfo {
	out := make([]VersionInfo, 0, len(e.Versions))
	for _, v := range e.Versions {
		vi := VersionInfo{Name: v.Name, Status: Status(v, now)}
		if !v.EOL.IsZero() {
			vi.EOL = v.EOL.Format("2006-01-02")
		}
		out = append(out, vi)
	}
	return out
}

// Lookup finds an offered version by exact name. User input is never spliced into an image tag.
func Lookup(engine, version string) (Version, error) {
	e, ok := Engines[engine]
	if !ok {
		return Version{}, fmt.Errorf("unknown engine %q", engine)
	}
	names := make([]string, 0, len(e.Versions))
	for _, v := range e.Versions {
		if v.Name == version {
			return v, nil
		}
		names = append(names, v.Name)
	}
	return Version{}, fmt.Errorf("%s %q is not available (choose one of %s)", engine, version, strings.Join(names, ", "))
}

// ErrEOL is returned by CheckCreate for a version past its end of life.
type ErrEOL struct{ Engine, Version, Date string }

func (e *ErrEOL) Error() string {
	return fmt.Sprintf("%s %s reached end of life on %s", e.Engine, e.Version, e.Date)
}

// CheckCreate is the one gate for new database servers: the version must be in the
// catalog and not past EOL. It returns the status so callers can warn on "ending".
func CheckCreate(engine, version string, now time.Time) (string, error) {
	v, err := Lookup(engine, version)
	if err != nil {
		return "", err
	}
	st := Status(v, now)
	if st == StatusEOL {
		return st, &ErrEOL{engine, version, v.EOL.Format("2006-01-02")}
	}
	return st, nil
}

// CheckUpgrade validates a major upgrade from one catalog version to another: both are in the
// catalog (exact names), the target is newer (earlier in the list, which is newest first) and is not
// past its end of life. It returns the target's status.
func CheckUpgrade(engine, from, to string, now time.Time) (string, error) {
	st, err := CheckCreate(engine, to, now)
	if err != nil {
		return st, err
	}
	cur, err := Lookup(engine, from)
	if err != nil {
		return "", fmt.Errorf("the current version %s %q is not in the catalog: cannot tell what is newer", engine, from)
	}
	for _, v := range Engines[engine].Versions {
		switch v.Name {
		case to:
			if to == cur.Name {
				return "", fmt.Errorf("%s is already on %s", engine, to)
			}
			return st, nil
		case cur.Name:
			return "", fmt.Errorf("%s %s is not newer than %s: only upgrades are possible", engine, to, from)
		}
	}
	return st, nil
}

// ImageFor returns the image of an engine version.
func ImageFor(engine, version string) (string, error) {
	if _, err := Lookup(engine, version); err != nil {
		return "", err
	}
	if f, ok := myFamilies[engine]; ok {
		return f.image + version, nil
	}
	switch engine {
	case Postgres:
		return "docker.io/library/postgres:" + version, nil
	case Redis:
		return "docker.io/library/redis:" + version + "-alpine", nil
	default:
		return "docker.io/library/mongo:" + version, nil
	}
}

// Preset is a sizing preset: container limit plus engine tuning derived from it.
type Preset struct {
	Name     string `json:"name"`
	MemoryMB int    `json:"memory_mb"`
	CPU      int    `json:"cpu_millis"`
	MaxConns int    `json:"max_connections"`
	QuotaMB  int    `json:"storage_quota_mb"` // default storage quota of a dedicated server
}

var Presets = []Preset{
	{"nano", 128, 250, 25, 1024},
	{"micro", 256, 500, 50, 2048},
	{"small", 512, 1000, 100, 5120},
	{"medium", 1024, 2000, 150, 10240},
	{"large", 2048, 4000, 200, 20480},
	{"xlarge", 4096, 8000, 300, 51200},
}

// SharedQuotaMB is the default storage quota of a logical database on a shared server.
const SharedQuotaMB = 1024

func PresetByName(name string) (Preset, bool) {
	for _, p := range Presets {
		if p.Name == name {
			return p, true
		}
	}
	return Preset{}, false
}

// Credentials identify the database a service connects to.
type Credentials struct {
	Host     string
	Port     int
	DBName   string
	Username string
	Password string
	RootPass string // shared servers: superuser password
	ReadOnly bool   // over its quota: a new account gets no right to add data (see readonly.go)
}

// ServerSpec builds the service spec of a database server container.
// For dedicated servers creds are the app credentials; for shared servers only RootPass is used.
func ServerSpec(engine, version string, preset Preset, shared bool, c Credentials) (model.ServiceSpec, error) {
	e, ok := Engines[engine]
	if !ok {
		return model.ServiceSpec{}, fmt.Errorf("unknown engine %q", engine)
	}
	image, err := ImageFor(engine, version)
	if err != nil {
		return model.ServiceSpec{}, err
	}
	mem := preset.MemoryMB
	if mem < e.MinMemoryMB {
		mem = e.MinMemoryMB
	}
	spec := model.ServiceSpec{
		Port:     e.Port,
		Replicas: 1,
		Image:    image,
		Resources: model.Resources{
			MemoryLimitMB: mem, MemoryRequestMB: mem,
			CPULimitMillis: preset.CPU, CPURequestMillis: preset.CPU / 4,
		},
		QoS:         model.QoSGuaranteed,
		HealthCheck: model.HealthCheck{Type: "tcp", TimeoutSec: 180},
		Volumes:     []model.Volume{{Name: "data", Path: e.DataPath}},
		Env:         map[string]string{},
		Language:    engine,
	}
	switch engine {
	case Postgres:
		shm := mem / 4
		spec.Env["PGDATA"] = e.DataPath + "/pgdata"
		if shared {
			spec.Env["POSTGRES_USER"] = "postgres"
			spec.Env["POSTGRES_PASSWORD"] = c.RootPass
		} else {
			spec.Env["POSTGRES_USER"] = c.Username
			spec.Env["POSTGRES_PASSWORD"] = c.Password
			spec.Env["POSTGRES_DB"] = c.DBName
		}
		spec.Command = []string{"docker-entrypoint.sh", "postgres",
			"-c", "shared_buffers=" + strconv.Itoa(shm) + "MB",
			"-c", "effective_cache_size=" + strconv.Itoa(mem*3/4) + "MB",
			"-c", "work_mem=" + strconv.Itoa(max(1, mem/preset.MaxConns/2)) + "MB",
			"-c", "maintenance_work_mem=" + strconv.Itoa(max(16, mem/16)) + "MB",
			"-c", "max_connections=" + strconv.Itoa(preset.MaxConns),
		}
	case MySQL, MariaDB:
		f := myFamilies[engine]
		spec.Env[f.envPrefix+"_ROOT_PASSWORD"] = firstNonEmpty(c.RootPass, c.Password)
		if !shared {
			spec.Env[f.envPrefix+"_DATABASE"] = c.DBName
			spec.Env[f.envPrefix+"_USER"] = c.Username
			spec.Env[f.envPrefix+"_PASSWORD"] = c.Password
		}
		spec.Command = append([]string{"docker-entrypoint.sh", f.server,
			"--innodb-buffer-pool-size=" + strconv.Itoa(max(32, mem*45/100)) + "M",
			"--max-connections=" + strconv.Itoa(preset.MaxConns),
			"--skip-name-resolve",
		}, f.serverArgs...)
	case Redis:
		// DEBUG RELOAD (restore, see Restore) is allowed from inside the container only.
		spec.Command = []string{"redis-server", "--requirepass", c.Password, "--appendonly", "yes",
			"--maxmemory", strconv.Itoa(max(16, mem*80/100)) + "mb", "--maxmemory-policy", "noeviction",
			"--enable-debug-command", "local"}
	case Mongo:
		spec.Env["MONGO_INITDB_ROOT_USERNAME"] = c.Username
		spec.Env["MONGO_INITDB_ROOT_PASSWORD"] = c.Password
		cache := float64(mem) * 0.4 / 1024
		if cache < 0.25 {
			cache = 0.25
		}
		spec.Command = []string{"docker-entrypoint.sh", "mongod", "--wiredTigerCacheSizeGB", strconv.FormatFloat(cache, 'f', 2, 64)}
	}
	return spec, nil
}

// URL builds the connection string for a linked service.
func URL(engine string, c Credentials) string {
	user := url.UserPassword(c.Username, c.Password)
	host := c.Host + ":" + strconv.Itoa(c.Port)
	switch engine {
	case Postgres:
		return (&url.URL{Scheme: "postgres", User: user, Host: host, Path: "/" + c.DBName, RawQuery: "sslmode=disable"}).String()
	case MySQL, MariaDB:
		return (&url.URL{Scheme: "mysql", User: user, Host: host, Path: "/" + c.DBName}).String()
	case Redis:
		return (&url.URL{Scheme: "redis", User: url.UserPassword("default", c.Password), Host: host}).String()
	case Mongo:
		return (&url.URL{Scheme: "mongodb", User: user, Host: host, Path: "/" + c.DBName, RawQuery: "authSource=admin"}).String()
	}
	return ""
}

// Command is something to execute inside the database server container.
type Command struct {
	Cmd   []string
	Env   []string
	Stdin string
}

// pgAdminEnv goes with every psql that runs as the superuser of a shared server.
// A tenant owns its database, so it can set the search_path of whoever connects
// to it (ALTER DATABASE ... SET) and create functions, views and operators that
// an unqualified name then resolves to, with the superuser's rights. A setting
// sent by the client wins over that one: only the system catalog is searched.
const pgAdminEnv = "PGOPTIONS=-c search_path=pg_catalog"

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
func quoteLit(s string) string   { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
func quoteMy(s string) string    { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }

// CreateLogical returns the command that creates a database and its owner on a shared server.
func CreateLogical(engine string, c Credentials, maxConns int) (Command, error) {
	switch engine {
	case Postgres:
		sql := fmt.Sprintf(`DO $$ BEGIN
IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = %[1]s) THEN
  CREATE ROLE %[2]s LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS PASSWORD %[3]s CONNECTION LIMIT %[4]d;
END IF; END $$;
SELECT 'CREATE DATABASE %[5]s OWNER %[2]s' WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = %[6]s)\gexec
REVOKE ALL ON DATABASE %[5]s FROM PUBLIC;
GRANT ALL ON DATABASE %[5]s TO %[2]s;
`, quoteLit(c.Username), quoteIdent(c.Username), quoteLit(c.Password), maxConns, quoteIdent(c.DBName), quoteLit(c.DBName))
		return Command{Cmd: []string{"psql", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", "postgres"}, Env: []string{pgAdminEnv}, Stdin: sql}, nil
	case MySQL, MariaDB:
		f := myFamilies[engine]
		sql := fmt.Sprintf("CREATE DATABASE IF NOT EXISTS %s;\nCREATE USER IF NOT EXISTS %s@'%%' IDENTIFIED BY %s WITH MAX_USER_CONNECTIONS %d;\nGRANT ALL PRIVILEGES ON %s.* TO %s@'%%';\nFLUSH PRIVILEGES;\n",
			quoteMy(c.DBName), quoteLit(c.Username), quoteLit(c.Password), maxConns, quoteMy(c.DBName), quoteLit(c.Username))
		return Command{Cmd: f.cmd("-uroot"), Env: []string{"MYSQL_PWD=" + c.RootPass}, Stdin: sql}, nil
	}
	return Command{}, fmt.Errorf("%s does not support shared servers", engine)
}

// DropLogical removes a database and its owner from a shared server.
func DropLogical(engine string, c Credentials) (Command, error) {
	switch engine {
	case Postgres:
		sql := fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE);\nDROP ROLE IF EXISTS %s;\n", quoteIdent(c.DBName), quoteIdent(c.Username))
		return Command{Cmd: []string{"psql", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", "postgres"}, Env: []string{pgAdminEnv}, Stdin: sql}, nil
	case MySQL, MariaDB:
		f := myFamilies[engine]
		sql := fmt.Sprintf("DROP DATABASE IF EXISTS %s;\nDROP USER IF EXISTS %s@'%%';\n", quoteMy(c.DBName), quoteLit(c.Username))
		return Command{Cmd: f.cmd("-uroot"), Env: []string{"MYSQL_PWD=" + c.RootPass}, Stdin: sql}, nil
	}
	return Command{}, fmt.Errorf("%s does not support shared servers", engine)
}

// dumpLockWait is how long a dump waits for a lock on a table before it fails: a
// session of the database can hold one for as long as it likes.
const dumpLockWait = 60 // seconds

// Backup returns a command whose stdout is a full dump of one database.
func Backup(engine string, shared bool, c Credentials) (Command, string, error) {
	switch engine {
	case Postgres:
		user := c.Username
		if shared {
			user = "postgres"
		}
		return Command{Cmd: []string{"pg_dump", "-U", user, "-Fc", fmt.Sprintf("--lock-wait-timeout=%ds", dumpLockWait), "-d", c.DBName}}, "dump", nil
	case MySQL, MariaDB:
		f := myFamilies[engine]
		env := []string{"MYSQL_PWD=" + firstNonEmpty(c.RootPass, c.Password)}
		args := []string{"-uroot", "--single-transaction", "--routines", "--databases", c.DBName}
		if f.dumpInitCommand {
			return Command{Cmd: append([]string{f.dump, fmt.Sprintf("--init-command=SET SESSION lock_wait_timeout=%d", dumpLockWait)}, args...), Env: env}, "sql", nil
		}
		// No option for it: a session takes the server's value when it starts, so that
		// one is lowered for the moment in which the dump connects.
		script := fmt.Sprintf(`W=$("$C" -uroot -N -e "SELECT @@global.lock_wait_timeout") || exit 1
[ "$W" != %[1]d ] || W=DEFAULT
"$C" -uroot -e "SET GLOBAL lock_wait_timeout=%[1]d" || exit 1
{ sleep 2; "$C" -uroot -e "SET GLOBAL lock_wait_timeout=$W"; } >/dev/null &
"$D" "$@"; rc=$?; wait; exit $rc`, dumpLockWait)
		return Command{Cmd: append([]string{"sh", "-c", script, "sh"}, args...), Env: append(env, "C="+f.client, "D="+f.dump)}, "sql", nil
	case Redis:
		return Command{Cmd: []string{"sh", "-c", "redis-cli --no-auth-warning -a \"$REDIS_PASSWORD\" SAVE >/dev/null && cat /data/dump.rdb"}, Env: []string{"REDIS_PASSWORD=" + c.Password}}, "rdb", nil
	case Mongo:
		return Command{Cmd: []string{"mongodump", "--quiet", "--archive", "--gzip", "-u", c.Username, "-p", c.Password, "--authenticationDatabase", "admin"}}, "archive.gz", nil
	}
	return Command{}, "", fmt.Errorf("unknown engine %q", engine)
}

// Verify returns a command that reads a dump (from Backup) on stdin, restores
// it into a scratch database named scratch on the same server, prints the
// number of tables (collections, keys) it holds on its last line, and drops
// the scratch database again. The live database is not touched.
func Verify(engine string, shared bool, c Credentials, scratch string) (Command, error) {
	switch engine {
	case Postgres:
		// $A creates and drops the throwaway database (on a shared server that
		// needs the superuser). The restore of the untrusted dump, however,
		// always runs as the database's own login role ($U) into a scratch
		// database it owns — never as the superuser — so a crafted dump cannot
		// escalate through RESET ROLE. See Restore for the full rationale.
		admin := c.Username
		if shared {
			admin = "postgres"
		}
		script := `set -u
psql -U "$A" -d postgres -v ON_ERROR_STOP=1 -qc "DROP DATABASE IF EXISTS \"$V\"" -c "CREATE DATABASE \"$V\" OWNER \"$U\"" >/dev/null || exit 1
PGPASSWORD="$P" pg_restore -U "$U" --no-owner --no-acl -d "$V" 2>/tmp/verify.err; rc=$?
n=$(psql -U "$A" -d "$V" -tAc "SELECT count(*) FROM information_schema.tables WHERE table_schema NOT IN ('pg_catalog','information_schema')")
psql -U "$A" -d postgres -qc "DROP DATABASE IF EXISTS \"$V\" WITH (FORCE)" >/dev/null
if [ $rc -ne 0 ]; then tail -3 /tmp/verify.err >&2; fi
rm -f /tmp/verify.err
[ -n "$n" ] || exit 1
echo "$n"`
		return Command{Cmd: []string{"sh", "-c", script}, Env: []string{pgAdminEnv, "A=" + admin, "U=" + c.Username, "P=" + c.Password, "V=" + scratch}}, nil
	case MySQL, MariaDB:
		f := myFamilies[engine]
		if shared {
			// The dump is the tenant's: replay it as a user that exists for this check
			// only and can reach nothing but the scratch database (see myReplayFlags).
			script := `set -eu
Q=$(printf '\140')
R=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')
root() { MYSQL_PWD="$ROOT_PASS" "$C" -uroot "$@"; }
trap 'root -e "DROP DATABASE IF EXISTS $Q$V$Q; DROP USER IF EXISTS '"'"'$VU'"'"'@'"'"'%'"'"'"' EXIT
root <<SQL
DROP DATABASE IF EXISTS $Q$V$Q;
CREATE DATABASE $Q$V$Q;
DROP USER IF EXISTS '$VU'@'%';
CREATE USER '$VU'@'%' IDENTIFIED BY '$R';
GRANT ALL PRIVILEGES ON $Q$V$Q.* TO '$VU'@'%';
SET GLOBAL log_bin_trust_function_creators=1;
SQL
sed -e "s/^CREATE DATABASE \(.*\)$Q$D$Q/CREATE DATABASE \1$Q$V$Q/" -e "s/^USE $Q$D$Q;/USE $Q$V$Q;/" | ` + myStripDefiner + ` | MYSQL_PWD="$R" "$C" ` + myReplayFlags + ` -h127.0.0.1 -u"$VU"
root -N -e "SELECT count(*) FROM information_schema.tables WHERE table_schema='$V'"`
			return Command{Cmd: []string{"sh", "-c", script}, Env: []string{"ROOT_PASS=" + c.RootPass, "C=" + f.client, "D=" + c.DBName, "V=" + scratch, "VU=" + verifyUser(scratch)}}, nil
		}
		// The dump names its database (--databases): point it at the scratch one.
		// BQ stands for a backquote, escaped (\`) inside the shell's double quotes.
		script := strings.ReplaceAll(`set -eu
sed -e "s/^CREATE DATABASE \(.*\)\BQ$D\BQ/CREATE DATABASE \1\BQ$V\BQ/" -e "s/^USE \BQ$D\BQ;/USE \BQ$V\BQ;/" | $C -uroot
n=$($C -uroot -N -e "SELECT count(*) FROM information_schema.tables WHERE table_schema='$V'")
$C -uroot -e "DROP DATABASE IF EXISTS \BQ$V\BQ"
echo "$n"`, "BQ", "`")
		return Command{Cmd: []string{"sh", "-c", script}, Env: []string{"MYSQL_PWD=" + firstNonEmpty(c.RootPass, c.Password), "C=" + f.client, "D=" + c.DBName, "V=" + scratch}}, nil
	case Mongo:
		script := `set -eu
A="-u $MU -p $MP --authenticationDatabase admin"
mongorestore --quiet --archive --gzip $A --nsInclude="$D.*" --nsFrom="$D.*" --nsTo="$V.*" --drop
n=$(mongosh --quiet $A --eval "db.getSiblingDB('$V').getCollectionNames().length")
mongosh --quiet $A --eval "db.getSiblingDB('$V').dropDatabase()" >/dev/null
echo "$n"`
		return Command{Cmd: []string{"sh", "-c", script}, Env: []string{"MU=" + c.Username, "MP=" + c.Password, "D=" + c.DBName, "V=" + scratch}}, nil
	case Redis:
		// A Redis dump is the whole dataset: check the file instead of loading it.
		script := `set -eu
cat > /tmp/verify.rdb
redis-check-rdb /tmp/verify.rdb >/tmp/verify.out 2>&1 || { tail -3 /tmp/verify.out >&2; rm -f /tmp/verify.*; exit 1; }
n=$(grep -o 'keys read: [0-9]*' /tmp/verify.out | grep -o '[0-9]*$' || echo 0)
rm -f /tmp/verify.*
echo "${n:-0}"`
		return Command{Cmd: []string{"sh", "-c", script}}, nil
	}
	return Command{}, fmt.Errorf("unknown engine %q", engine)
}

// Replaying a dump of the MySQL family on a shared server. The dump is the
// tenant's (its own backup, a file it uploaded, or text its "source server" sent
// to the dump tool), so it runs as the tenant's own user, and the client that
// reads it, a process inside the shared server, must obey nothing but SQL:
//   - --binary-mode turns off the client's own commands (\! runs a shell);
//   - --local-infile=0 refuses LOAD DATA LOCAL, which reads the server's files.
const myReplayFlags = "--binary-mode --local-infile=0"

// myStripDefiner drops the DEFINER of views, triggers, events and routines: an
// ordinary user may only create them as itself, which is the default. The four
// patterns are how the dump tools write them; row data never starts a line so.
const myStripDefiner = "LC_ALL=C sed -E " +
	"-e '/^(CREATE|\\/\\*!50013|\\/\\*!50003 CREATE\\*\\/ \\/\\*!50017|\\/\\*!50106 CREATE\\*\\/ \\/\\*!50117) DEFINER=/s/ DEFINER=`[^`]*`(@`[^`]*`)?/ /'"

// myReplay is the shell pipeline that replays the dump on stdin as $DST_USER.
func myReplay(f myFamily, args ...string) string {
	return myStripDefiner + ` | MYSQL_PWD="$DST_PASS" ` + strings.Join(f.cmd(append([]string{myReplayFlags, "-h127.0.0.1", `-u"$DST_USER"`}, args...)...), " ")
}

// myAllowRoutines lets ordinary users create functions and triggers while the
// binary log is on (the MySQL default), as the replay as root could.
func myAllowRoutines(f myFamily) string {
	return `MYSQL_PWD="$ROOT_PASS" ` + f.client + ` -uroot -e "SET GLOBAL log_bin_trust_function_creators=1" || exit 1
`
}

// verifyUser names the user of a scratch database (at most 32 characters).
func verifyUser(scratch string) string {
	return fmt.Sprintf("paas_v_%x", sha256.Sum256([]byte(scratch)))[:31]
}

// Restore returns a command that reads a dump on stdin. foreign says the dump was taken on another
// server (a move): the roles its ACLs name may not exist here (pg_restore would exit non-zero), and
// a Mongo dump carries the source's admin users, which must not replace the new server's own root.
func Restore(engine string, shared bool, c Credentials, foreign bool) (Command, error) {
	switch engine {
	case Postgres:
		// Restore as the database's own login role, never as the "postgres"
		// superuser. The dump is attacker-controlled (a tenant's own backup, or
		// an imported source), and a superuser restore is a known
		// privilege-escalation path: a crafted custom-format archive can issue
		// RESET ROLE / SET SESSION AUTHORIZATION to shed any --role and regain
		// the superuser session, then run COPY ... TO PROGRAM, CREATE FUNCTION
		// ... LANGUAGE c, and so reach RCE and every other tenant's data on a
		// shared server. The tenant role owns its database, so it can replace
		// every object it holds; and because it is NOSUPERUSER, RESET ROLE only
		// ever lands back on that same unprivileged login role.
		cmd := []string{"pg_restore", "-U", c.Username, "--clean", "--if-exists", "--no-owner", "-d", c.DBName}
		if foreign {
			cmd = append(cmd, "--no-acl") // extra users get their grants again from CreateUser
		}
		return Command{Cmd: cmd, Env: []string{"PGPASSWORD=" + c.Password}}, nil
	case MySQL, MariaDB:
		f := myFamilies[engine]
		if shared {
			return Command{Cmd: []string{"sh", "-c", myAllowRoutines(f) + myReplay(f)},
				Env: []string{"ROOT_PASS=" + c.RootPass, "DST_USER=" + c.Username, "DST_PASS=" + c.Password}}, nil
		}
		return Command{Cmd: f.cmd("-uroot"), Env: []string{"MYSQL_PWD=" + firstNonEmpty(c.RootPass, c.Password)}}, nil
	case Mongo:
		cmd := []string{"mongorestore", "--quiet", "--archive", "--gzip", "-u", c.Username, "-p", c.Password, "--authenticationDatabase", "admin"}
		if foreign {
			// A new server starts empty: nothing to drop, and admin.* (users, system.version) of the
			// old server would clobber what the new one just initialised.
			cmd = append(cmd, "--nsExclude=admin.*", "--nsExclude=config.*")
		} else {
			// The server's accounts stay as they are: those of the dump may have an older password.
			cmd = append(cmd, "--drop", "--nsExclude=admin.system.*")
		}
		return Command{Cmd: cmd}, nil
	case Redis:
		// The dump replaces the dataset: load it with DEBUG RELOAD (servers created
		// before Redis restores were supported need a restart to allow it), then
		// rewrite the append-only file from the loaded data.
		script := `set -e
cli() { redis-cli --no-auth-warning -a "$REDIS_PASSWORD" "$@"; }
cat > /data/restore.rdb
cli CONFIG SET appendonly no >/dev/null
cp /data/restore.rdb "$(cli CONFIG GET dir | tail -1)/$(cli CONFIG GET dbfilename | tail -1)"
rm -f /data/restore.rdb
if ! out=$(cli DEBUG RELOAD NOSAVE 2>&1) || [ "$out" != OK ]; then
  cli CONFIG SET appendonly yes >/dev/null
  echo "DEBUG RELOAD refused ($out): restart the database once, then restore again" >&2
  exit 1
fi
cli CONFIG SET appendonly yes >/dev/null`
		return Command{Cmd: []string{"sh", "-c", script}, Env: []string{"REDIS_PASSWORD=" + c.Password}}, nil
	}
	return Command{}, fmt.Errorf("restore is not supported for %s yet", engine)
}

// Stats returns a command printing the database's size in bytes and its open connections.
func Stats(engine string, shared bool, c Credentials) (Command, error) {
	switch engine {
	case Postgres:
		user := c.Username
		if shared {
			user = "postgres"
		}
		q := fmt.Sprintf("SELECT pg_database_size(%[1]s), (SELECT count(*) FROM pg_stat_activity WHERE datname = %[1]s)", quoteLit(c.DBName))
		return Command{Cmd: []string{"psql", "-At", "-F", " ", "-U", user, "-d", "postgres", "-c", q}, Env: []string{pgAdminEnv}}, nil
	case MySQL, MariaDB:
		f := myFamilies[engine]
		q := fmt.Sprintf("SELECT (SELECT COALESCE(SUM(data_length+index_length),0) FROM information_schema.tables WHERE table_schema=%[1]s), (SELECT COUNT(*) FROM information_schema.processlist WHERE db=%[1]s)", quoteLit(c.DBName))
		return Command{Cmd: f.cmd("-uroot", "-N", "-B", "-e", q), Env: []string{"MYSQL_PWD=" + firstNonEmpty(c.RootPass, c.Password)}}, nil
	case Redis:
		return Command{Cmd: []string{"sh", "-c", `redis-cli --no-auth-warning -a "$REDIS_PASSWORD" INFO | awk -F: '/^used_memory:/{m=$2} /^connected_clients:/{c=$2} END{gsub(/\r/,"",m); gsub(/\r/,"",c); print m, c}'`}, Env: []string{"REDIS_PASSWORD=" + c.Password}}, nil
	case Mongo:
		js := `const t = db.getSiblingDB("admin").runCommand({listDatabases: 1}).totalSize; print(t + " " + db.serverStatus().connections.current)`
		return Command{Cmd: []string{"mongosh", "--quiet", "-u", c.Username, "-p", c.Password, "--authenticationDatabase", "admin", "--eval", js}}, nil
	}
	return Command{}, fmt.Errorf("unknown engine %q", engine)
}

// VersionCommand prints the exact server version.
func VersionCommand(engine string, shared bool, c Credentials) Command {
	switch engine {
	case Postgres:
		user := c.Username
		if shared {
			user = "postgres"
		}
		return Command{Cmd: []string{"psql", "-At", "-U", user, "-d", "postgres", "-c", "SHOW server_version"}, Env: []string{pgAdminEnv}}
	case MySQL, MariaDB:
		f := myFamilies[engine]
		return Command{Cmd: f.cmd("-uroot", "-N", "-B", "-e", "SELECT VERSION()"), Env: []string{"MYSQL_PWD=" + firstNonEmpty(c.RootPass, c.Password)}}
	case Redis:
		return Command{Cmd: []string{"redis-server", "--version"}}
	default:
		return Command{Cmd: []string{"mongod", "--version"}}
	}
}

// ParseVersion extracts the version number from VersionCommand's output.
func ParseVersion(out string) string {
	m := versionRe.FindString(out)
	return m
}

var versionRe = regexp.MustCompile(`\d+\.\d+(\.\d+)?`)

// ParseStats reads the output of Stats.
func ParseStats(out string) (size int64, conns int, err error) {
	f := strings.Fields(out)
	if len(f) < 2 {
		return 0, 0, fmt.Errorf("unexpected stats output %q", strings.TrimSpace(out))
	}
	size, err = strconv.ParseInt(strings.SplitN(f[len(f)-2], ".", 2)[0], 10, 64)
	if err != nil {
		return 0, 0, err
	}
	conns, err = strconv.Atoi(f[len(f)-1])
	return size, conns, err
}

// Extra users: "readonly" can read every table, "readwrite" can also change rows.
// Neither can change the schema; the owner account keeps that.

// CreateUser returns the command adding a user with a role to the database.
func CreateUser(engine string, shared bool, c Credentials, name, password, role string) (Command, error) {
	if role != "readonly" && role != "readwrite" {
		return Command{}, fmt.Errorf("role must be readonly or readwrite")
	}
	switch engine {
	case Postgres:
		priv := "SELECT"
		if role == "readwrite" {
			priv = "SELECT, INSERT, UPDATE, DELETE"
		}
		seq := "SELECT"
		if role == "readwrite" {
			seq = "USAGE, SELECT, UPDATE"
		}
		u, owner, db := quoteIdent(name), quoteIdent(c.Username), quoteIdent(c.DBName)
		sql := fmt.Sprintf(`CREATE ROLE %[1]s LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS PASSWORD %[2]s CONNECTION LIMIT 20;
GRANT CONNECT ON DATABASE %[3]s TO %[1]s;
\c %[3]s
GRANT USAGE ON SCHEMA public TO %[1]s;
GRANT %[4]s ON ALL TABLES IN SCHEMA public TO %[1]s;
GRANT %[5]s ON ALL SEQUENCES IN SCHEMA public TO %[1]s;
ALTER DEFAULT PRIVILEGES FOR ROLE %[6]s IN SCHEMA public GRANT %[4]s ON TABLES TO %[1]s;
ALTER DEFAULT PRIVILEGES FOR ROLE %[6]s IN SCHEMA public GRANT %[5]s ON SEQUENCES TO %[1]s;
`, u, quoteLit(password), db, priv, seq, owner)
		admin := c.Username
		if shared {
			admin = "postgres"
		}
		return Command{Cmd: []string{"psql", "-v", "ON_ERROR_STOP=1", "-U", admin, "-d", "postgres"}, Env: []string{pgAdminEnv}, Stdin: sql}, nil
	case MySQL, MariaDB:
		f := myFamilies[engine]
		priv := "SELECT"
		switch {
		case role == "readwrite" && c.ReadOnly:
			priv = "SELECT, DELETE"
		case role == "readwrite":
			priv = "SELECT, INSERT, UPDATE, DELETE"
		}
		sql := fmt.Sprintf("CREATE USER %[1]s@'%%' IDENTIFIED BY %[2]s WITH MAX_USER_CONNECTIONS 20;\nGRANT %[3]s ON %[4]s.* TO %[1]s@'%%';\nFLUSH PRIVILEGES;\n",
			quoteLit(name), quoteLit(password), priv, quoteMy(c.DBName))
		return Command{Cmd: f.cmd("-uroot"), Env: []string{"MYSQL_PWD=" + firstNonEmpty(c.RootPass, c.Password)}, Stdin: sql}, nil
	}
	return Command{}, fmt.Errorf("extra users are supported for PostgreSQL and MySQL")
}

// DropUser removes an extra user.
func DropUser(engine string, shared bool, c Credentials, name string) (Command, error) {
	switch engine {
	case Postgres:
		u, owner, db := quoteIdent(name), quoteIdent(c.Username), quoteIdent(c.DBName)
		sql := fmt.Sprintf(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = %[4]s;
\c %[3]s
ALTER DEFAULT PRIVILEGES FOR ROLE %[2]s IN SCHEMA public REVOKE ALL ON TABLES FROM %[1]s;
ALTER DEFAULT PRIVILEGES FOR ROLE %[2]s IN SCHEMA public REVOKE ALL ON SEQUENCES FROM %[1]s;
REVOKE ALL ON ALL TABLES IN SCHEMA public FROM %[1]s;
REVOKE ALL ON ALL SEQUENCES IN SCHEMA public FROM %[1]s;
REVOKE ALL ON SCHEMA public FROM %[1]s;
\c postgres
REVOKE ALL ON DATABASE %[3]s FROM %[1]s;
DROP ROLE IF EXISTS %[1]s;
`, u, owner, db, quoteLit(name))
		admin := c.Username
		if shared {
			admin = "postgres"
		}
		return Command{Cmd: []string{"psql", "-v", "ON_ERROR_STOP=1", "-U", admin, "-d", "postgres"}, Env: []string{pgAdminEnv}, Stdin: sql}, nil
	case MySQL, MariaDB:
		f := myFamilies[engine]
		sql := fmt.Sprintf("DROP USER IF EXISTS %s@'%%';\n", quoteLit(name))
		return Command{Cmd: f.cmd("-uroot"), Env: []string{"MYSQL_PWD=" + firstNonEmpty(c.RootPass, c.Password)}, Stdin: sql}, nil
	}
	return Command{}, fmt.Errorf("extra users are supported for PostgreSQL and MySQL")
}

// SetPassword changes a user's password.
func SetPassword(engine string, shared bool, c Credentials, name, password string) (Command, error) {
	switch engine {
	case Postgres:
		admin := c.Username
		if shared {
			admin = "postgres"
		}
		return Command{Cmd: []string{"psql", "-v", "ON_ERROR_STOP=1", "-U", admin, "-d", "postgres"}, Env: []string{pgAdminEnv},
			Stdin: fmt.Sprintf("ALTER ROLE %s PASSWORD %s;\n", quoteIdent(name), quoteLit(password))}, nil
	case MySQL, MariaDB:
		f := myFamilies[engine]
		return Command{Cmd: f.cmd("-uroot"), Env: []string{"MYSQL_PWD=" + firstNonEmpty(c.RootPass, c.Password)},
			Stdin: fmt.Sprintf("ALTER USER %s@'%%' IDENTIFIED BY %s;\nFLUSH PRIVILEGES;\n", quoteLit(name), quoteLit(password))}, nil
	}
	return Command{}, fmt.Errorf("not supported for %s", engine)
}

// SetMainPassword gives the database's own account a new password (c holds the old
// one) and ends the sessions opened with the old. On a dedicated MySQL or MariaDB
// server root has the same password and follows. Not for Redis: its password is in
// the server's command line.
func SetMainPassword(engine string, shared bool, c Credentials, password string) (Command, error) {
	switch engine {
	case Postgres:
		cmd, err := SetPassword(engine, shared, c, c.Username, password)
		cmd.Stdin += fmt.Sprintf("SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE usename = %s AND pid <> pg_backend_pid() AND backend_type <> 'walsender';\n", quoteLit(c.Username))
		return cmd, err
	case MySQL, MariaDB:
		f := myFamilies[engine]
		names, pass := quoteLit(c.Username), " IDENTIFIED BY "+quoteLit(password)
		sql := "ALTER USER IF EXISTS " + names + "@'%'" + pass
		if !shared {
			sql += ", 'root'@'%'" + pass + ", 'root'@'localhost'" + pass
			names += ", 'root'"
		}
		script := `set -eu
printf '%s;\n' "$SQL" | "$C" -uroot
export MYSQL_PWD="$NEW_PWD"
k=$("$C" -uroot -N -e "SELECT CONCAT('KILL ', id, ';') FROM information_schema.processlist WHERE id <> CONNECTION_ID() AND user IN ($NAMES)")
printf '%s\n' "$k" | "$C" -uroot --force 2>/dev/null || true`
		old := firstNonEmpty(c.RootPass, c.Password)
		return Command{Cmd: []string{"sh", "-c", script}, Env: []string{"MYSQL_PWD=" + old, "NEW_PWD=" + firstNonEmpty(c.RootPass, password), "C=" + f.client, "SQL=" + sql, "NAMES=" + names}}, nil
	case Mongo:
		// Open sessions end when the server restarts.
		return Command{Cmd: []string{"sh", "-c", `mongosh --quiet -u "$MU" -p "$MP" --authenticationDatabase admin --eval 'db.getSiblingDB("admin").changeUserPassword(process.env.MU, process.env.NP)'`},
			Env: []string{"MU=" + c.Username, "MP=" + c.Password, "NP=" + password}}, nil
	}
	return Command{}, fmt.Errorf("not supported for %s", engine)
}

// StandbyPassword points a PostgreSQL standby at its primary with a new password
// (c holds the old one).
func StandbyPassword(c Credentials, password string) Command {
	return Command{Cmd: []string{"psql", "-v", "ON_ERROR_STOP=1", "-U", c.Username, "-d", "postgres"}, Env: []string{pgAdminEnv},
		Stdin: fmt.Sprintf("SELECT format('ALTER SYSTEM SET primary_conninfo = %%L', replace(current_setting('primary_conninfo'), %s, %s)) \\gexec\nSELECT pg_reload_conf();\n",
			quoteLit(c.Password), quoteLit(password))}
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// ImportExitDump is the exit code of an import whose source could not be dumped.
const ImportExitDump = 3

// importFile holds the dump during an import, on the data volume (not the
// container's root filesystem, which can be small).
func importFile(engine string) string { return Engines[engine].DataPath + "/.paas-import" }

// ImportFrom returns a command, run inside the database server, that copies
// the database at sourceURL into this one (existing objects are replaced).
// The source credentials travel in the environment, never on a command line.
func ImportFrom(engine string, shared bool, c Credentials, sourceURL string) (Command, error) {
	u, err := url.Parse(sourceURL)
	if err != nil || u.Host == "" {
		return Command{}, fmt.Errorf("invalid source URL")
	}
	file := importFile(engine)
	switch engine {
	case Postgres:
		if u.Scheme != "postgres" && u.Scheme != "postgresql" {
			return Command{}, fmt.Errorf("the source must be a postgres:// URL")
		}
		// Restore as the database's own login role, never the "postgres"
		// superuser: the source is tenant-supplied, so the dump it produces is
		// untrusted and a superuser restore would be a privilege-escalation path
		// (a crafted archive can RESET ROLE back to the superuser). See Restore.
		// PGPASSWORD authenticates the destination restore; the source password
		// travels inside SRC_URL, which libpq prefers for the pg_dump leg.
		src, err := pgImportSource(u)
		if err != nil {
			return Command{}, err
		}
		// pg_dump runs inside the server that pg_hba lets in from the loopback
		// without a password, as anyone: the name is resolved here, the address
		// checked, and the connection made to that address (hostaddr), so the
		// name cannot resolve to something else the second time.
		script := fmt.Sprintf(`F=%[1]s
IPS=$(getent ahosts "$SRC_HOST" | awk '{print $1}' | sort -u)
[ -n "$IPS" ] || { echo "cannot resolve $SRC_HOST" >&2; exit %[2]d; }
IP=
for i in $IPS; do
  case "$i" in
    127.*|0.*|::|::1|::ffff:127.*|::ffff:0.*) echo "the source must be another server, not $i" >&2; exit %[2]d;;
    *:*) IP=${IP:-$i};;
    *) case "$IP" in ''|*:*) IP=$i;; esac;;
  esac
done
pg_dump --no-owner --no-acl -Fc -d "${SRC_URL}hostaddr=$IP" -f "$F" || { rm -f "$F"; exit %[2]d; }
PGPASSWORD="$DST_PASS" pg_restore -U %[3]s --clean --if-exists --no-owner --no-acl -d %[4]s "$F"
rc=$?; rm -f "$F"; exit $rc`, shQuote(file), ImportExitDump, shQuote(c.Username), shQuote(c.DBName))
		return Command{Cmd: []string{"sh", "-c", script}, Env: []string{"SRC_URL=" + src, "SRC_HOST=" + u.Hostname(), "DST_PASS=" + c.Password}}, nil
	case MySQL, MariaDB:
		f := myFamilies[engine]
		if u.Scheme != "mysql" && u.Scheme != "mariadb" {
			return Command{}, fmt.Errorf("the source must be a mysql:// URL")
		}
		src := strings.TrimPrefix(u.Path, "/")
		if src == "" {
			return Command{}, fmt.Errorf("the source URL must name a database (mysql://user:pass@host:3306/name)")
		}
		if strings.HasPrefix(src, "-") {
			return Command{}, fmt.Errorf("invalid database name %q in the source URL", src) // would be an option of the dump tool
		}
		if err := checkImportHost(u); err != nil {
			return Command{}, err
		}
		pass, _ := u.User.Password()
		port := firstNonEmpty(u.Port(), "3306")
		// The image only carries its own family's dump tool, so that tool dumps whatever the
		// source is. mariadb-dump 11.4+ verifies the server certificate by default, which
		// fails against most MySQL servers, so only that tool gets the skip flag; mysqldump
		// does not verify. Options a tool may not know are probed, not assumed.
		sslProbe := ""
		if f.dumpSkipsCertCheck {
			sslProbe = "$D --help 2>/dev/null | grep -q ssl-verify-server-cert && OPTS=\"$OPTS --skip-ssl-verify-server-cert\"\n"
		}
		// On a shared server the dump is replayed as the tenant (see myReplayFlags);
		// a dedicated server is the tenant's own, root included.
		allow, replay := "", `MYSQL_PWD="$DST_PASS" `+f.client+" -uroot "+shQuote(c.DBName)
		env := []string{"DST_PASS=" + firstNonEmpty(c.RootPass, c.Password)}
		if shared {
			allow, replay = myAllowRoutines(f), myReplay(f, shQuote(c.DBName))
			env = []string{"ROOT_PASS=" + c.RootPass, "DST_USER=" + c.Username, "DST_PASS=" + c.Password}
		}
		script := fmt.Sprintf(`F=%[1]s
%[3]sD=%[4]s; OPTS=""
%[6]s$D --help 2>/dev/null | grep -q column-statistics && OPTS="$OPTS --column-statistics=0"
$D --help 2>/dev/null | grep -q set-gtid-purged && OPTS="$OPTS --set-gtid-purged=OFF"
MYSQL_PWD="$SRC_PASS" $D $OPTS -h "$SRC_HOST" -P "$SRC_PORT" -u "$SRC_USER" --single-transaction --routines --triggers --no-tablespaces "$SRC_DB" > "$F" || { rm -f "$F"; exit %[2]d; }
{ %[5]s; } < "$F"
rc=$?; rm -f "$F"; exit $rc`, shQuote(file), ImportExitDump, allow, f.dump, replay, sslProbe)
		return Command{Cmd: []string{"sh", "-c", script}, Env: append(env,
			"SRC_HOST="+u.Hostname(), "SRC_PORT="+port, "SRC_USER="+u.User.Username(), "SRC_PASS="+pass, "SRC_DB="+src)}, nil
	case Mongo:
		if u.Scheme != "mongodb" && u.Scheme != "mongodb+srv" {
			return Command{}, fmt.Errorf("the source must be a mongodb:// URL")
		}
		src := strings.TrimPrefix(u.Path, "/")
		if src == "" {
			return Command{}, fmt.Errorf("the source URL must name a database (mongodb://user:pass@host:27017/name)")
		}
		script := fmt.Sprintf(`F=%[1]s
mongodump --quiet --uri "$SRC_URL" --archive="$F" --gzip || { rm -f "$F"; exit %[2]d; }
mongorestore --quiet --archive="$F" --gzip --drop -u "$DST_USER" -p "$DST_PASS" --authenticationDatabase admin --nsFrom "$SRC_DB.*" --nsTo %[3]s
rc=$?; rm -f "$F"; exit $rc`, shQuote(file), ImportExitDump, shQuote(c.DBName+".*"))
		return Command{Cmd: []string{"sh", "-c", script}, Env: []string{"SRC_URL=" + sourceURL, "SRC_DB=" + src, "DST_USER=" + c.Username, "DST_PASS=" + c.Password}}, nil
	}
	return Command{}, fmt.Errorf("importing is not supported for %s; restore a dump file instead", engine)
}

var importHostRe = regexp.MustCompile(`^[A-Za-z0-9_]([A-Za-z0-9._-]*[A-Za-z0-9_.])?$`)

// checkImportHost accepts one host name or address that is not this server. libpq
// also takes lists of hosts and socket directories here: those are refused.
func checkImportHost(u *url.URL) error {
	h := u.Hostname()
	ip := net.ParseIP(h)
	if ip == nil && !importHostRe.MatchString(h) {
		return fmt.Errorf("invalid host %q in the source URL", h)
	}
	if ip != nil && (ip.IsLoopback() || ip.IsUnspecified()) || strings.EqualFold(strings.TrimSuffix(h, "."), "localhost") {
		return fmt.Errorf("the source must be another server, not %s", h)
	}
	return nil
}

// Parameters a PostgreSQL source URL may carry. The rest of libpq's list names
// another host (host, hostaddr, service) or files of the server (passfile, sslkey...).
var pgImportParams = []string{"sslmode", "sslnegotiation", "channel_binding", "gssencmode", "connect_timeout",
	"application_name", "options", "target_session_attrs", "keepalives", "keepalives_idle", "keepalives_interval", "keepalives_count"}

// pgImportSource rebuilds the source URL from its checked parts. The result ends
// where the script appends "hostaddr=<address>".
func pgImportSource(u *url.URL) (string, error) {
	if err := checkImportHost(u); err != nil {
		return "", err
	}
	q := u.Query()
	for k := range q {
		if !slices.Contains(pgImportParams, k) {
			return "", fmt.Errorf("the parameter %q is not supported in the source URL", k)
		}
	}
	clean := url.URL{Scheme: "postgres", User: u.User, Host: u.Host, Path: u.Path}
	if len(q) == 0 {
		return clean.String() + "?", nil
	}
	// libpq reads a "+" as itself, not as a space.
	return clean.String() + "?" + strings.ReplaceAll(q.Encode(), "+", "%20") + "&", nil
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'" }
