package backup

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/lib/pq"
)

type Connection struct {
	Host     string
	Port     int
	User     string
	Password string
	Major    string
}

type DumpExecutor interface {
	ServerMajor(ctx context.Context, conn Connection) (string, error)
	ListDatabases(ctx context.Context, conn Connection, skipInaccessible bool) ([]string, error)
	Dump(
		ctx context.Context, conn Connection, database, backupID, workDir string, hashTables bool,
	) (string, int64, map[string]TableHash, error)
}

type PGDumpExecutor struct {
	BinaryTemplate string
	Timeout        time.Duration
}

const listDatabasesQuery = "SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY datname"
const listAccessibleDatabasesQuery = "SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate " +
	"AND has_database_privilege(datname, 'CONNECT') ORDER BY datname"

// postgresScheme is the URL scheme and driver name for PostgreSQL connections,
// and postgresDatabase is the default database for initial connections.
const (
	postgresScheme   = "postgres"
	postgresDatabase = "postgres"
)

func NewPGDumpExecutor(timeout time.Duration) *PGDumpExecutor {
	return &PGDumpExecutor{BinaryTemplate: "/usr/local/bin/pg_dump-%s", Timeout: timeout}
}

func (e *PGDumpExecutor) ServerMajor(ctx context.Context, conn Connection) (string, error) {
	db, err := openPostgres(ctx, conn)
	if err != nil {
		return "", err
	}
	defer func() { _ = db.Close() }()

	var versionNum int
	if err := db.QueryRowContext(ctx, "SHOW server_version_num").Scan(&versionNum); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d", versionNum/10000), nil
}

func (e *PGDumpExecutor) ListDatabases(ctx context.Context, conn Connection, skipInaccessible bool) ([]string, error) {
	db, err := openPostgres(ctx, conn)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()

	query := listDatabasesQuery
	if skipInaccessible {
		query = listAccessibleDatabasesQuery
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var databases []string
	for rows.Next() {
		var database string
		if err := rows.Scan(&database); err != nil {
			return nil, err
		}
		databases = append(databases, database)
	}

	return databases, rows.Err()
}

func openPostgres(ctx context.Context, conn Connection) (*sql.DB, error) {
	return openPostgresDatabase(ctx, conn, postgresDatabase)
}

func openPostgresDatabase(ctx context.Context, conn Connection, database string) (*sql.DB, error) {
	dsn := url.URL{
		Scheme: postgresScheme,
		User:   url.UserPassword(conn.User, conn.Password),
		Host:   fmt.Sprintf("%s:%d", conn.Host, conn.Port),
		Path:   database,
	}
	query := dsn.Query()
	query.Set("sslmode", "disable")
	dsn.RawQuery = query.Encode()

	db, err := sql.Open(postgresScheme, dsn.String())
	if err != nil {
		return nil, err
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// Dump runs pg_dump of database into workDir. With hashTables, pg_dump runs in the snapshot of a REPEATABLE READ
// transaction that hashes every table meanwhile: the hashes describe exactly the dumped data.
func (e *PGDumpExecutor) Dump(
	ctx context.Context, conn Connection, database, backupID, workDir string, hashTables bool,
) (string, int64, map[string]TableHash, error) {
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return "", 0, nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, e.Timeout)
	defer cancel()

	fileName := fmt.Sprintf("%s-%s.dump", backupID, sanitizeName(database))
	path := filepath.Join(workDir, fileName)
	binary, err := e.binaryForConnection(ctx, conn)
	if err != nil {
		return "", 0, nil, err
	}

	args := []string{
		"-Fc",
		"-h", conn.Host,
		"-p", fmt.Sprintf("%d", conn.Port),
		"-U", conn.User,
		"-d", database,
		"-f", path,
	}
	var tx *sql.Tx
	if hashTables {
		db, err := openPostgresDatabase(ctx, conn, database)
		if err != nil {
			return "", 0, nil, err
		}
		defer func() { _ = db.Close() }()
		if tx, err = db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}); err != nil {
			return "", 0, nil, err
		}
		defer func() { _ = tx.Rollback() }() // after pg_dump: it must import the snapshot while tx is open
		var snapshot string
		if err := tx.QueryRowContext(ctx, "SELECT pg_export_snapshot()").Scan(&snapshot); err != nil {
			return "", 0, nil, err
		}
		args = append(args, "--snapshot="+snapshot)
	}

	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = append(os.Environ(), "PGPASSWORD="+conn.Password)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		return "", 0, nil, err
	}
	var hashes map[string]TableHash
	var hashErr error
	if tx != nil {
		hashes, hashErr = ComputeTableHashes(ctx, tx)
	}
	if err := cmd.Wait(); err != nil {
		_ = os.Remove(path)
		return "", 0, nil, fmt.Errorf("pg_dump failed for database %s: %w: %s",
			database, err, strings.TrimSpace(output.String()))
	}
	if hashErr != nil {
		_ = os.Remove(path)
		return "", 0, nil, fmt.Errorf("hash tables of database %s: %w", database, hashErr)
	}

	stat, err := os.Stat(path)
	if err != nil {
		return "", 0, nil, err
	}

	return path, stat.Size(), hashes, nil
}

func (e *PGDumpExecutor) binaryForConnection(ctx context.Context, conn Connection) (string, error) {
	major := conn.Major
	if major == "" {
		var err error
		major, err = e.ServerMajor(ctx, conn)
		if err != nil {
			return "", err
		}
	}
	binary := fmt.Sprintf(e.BinaryTemplate, major)
	if _, err := os.Stat(binary); err != nil {
		return "", fmt.Errorf("unsupported PostgreSQL major version %s: pg_dump binary %s is not available", major, binary)
	}
	return binary, nil
}

func sanitizeName(value string) string {
	value = strings.ReplaceAll(value, "/", "_")
	value = strings.ReplaceAll(value, "\\", "_")
	return value
}
