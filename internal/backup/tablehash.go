package backup

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
)

// TablesSuffix is appended to a dump object key to form the key of the per-table hashes of the dumped data.
const TablesSuffix = ".tables.json"

// TablesKey returns the key of the per-table hashes of the dump stored at dumpKey.
func TablesKey(dumpKey string) string { return dumpKey + TablesSuffix }

// TableHash is the row count and an order-independent hash of the rows of a table.
type TableHash struct {
	Rows int64  `json:"rows"`
	Hash string `json:"hash"`
}

// TablesFile is the content of the "<dump>.tables.json" object.
type TablesFile struct {
	Database string               `json:"database"`
	Tables   map[string]TableHash `json:"tables"`
}

// The text form of a row depends on these settings: both sides of a comparison use the same values.
var tableHashSettings = []string{
	"SET LOCAL DateStyle = 'ISO, MDY'",
	"SET LOCAL IntervalStyle = 'postgres'",
	"SET LOCAL TimeZone = 'UTC'",
	"SET LOCAL extra_float_digits = 3",
	"SET LOCAL bytea_output = 'hex'",
}

// listHashedTablesQuery lists the ordinary tables (and partitions) holding user data, without the system and
// extension tables.
const listHashedTablesQuery = `SELECT format('%I.%I', n.nspname, c.relname) FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind = 'r' AND n.nspname <> 'information_schema' AND n.nspname NOT LIKE 'pg\_%'
AND NOT EXISTS (SELECT 1 FROM pg_depend d
  WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')
ORDER BY 1`

// tableHashQuery sums a 64-bit hash of each row, so the result does not depend on the row order. hashtextextended
// is the fast built-in hash of hash partitioning (stable across versions): it detects accidental corruption, not
// deliberate tampering (the hashes are stored next to the dump anyway).
const tableHashQuery = `SELECT count(*), coalesce(sum(hashtextextended(t::text, 0)::numeric), 0)::text FROM %s t`

// ComputeTableHashes hashes every user table seen by tx, which must be a transaction (its snapshot is the data
// hashed, and the settings above are set for it only).
func ComputeTableHashes(ctx context.Context, tx *sql.Tx) (map[string]TableHash, error) {
	for _, setting := range tableHashSettings {
		if _, err := tx.ExecContext(ctx, setting); err != nil {
			return nil, err
		}
	}
	rows, err := tx.QueryContext(ctx, listHashedTablesQuery)
	if err != nil {
		return nil, err
	}
	var tables []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			_ = rows.Close()
			return nil, err
		}
		tables = append(tables, table)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	hashes := make(map[string]TableHash, len(tables))
	for _, table := range tables {
		var hash TableHash
		if err := tx.QueryRowContext(ctx, fmt.Sprintf(tableHashQuery, table)).Scan(&hash.Rows, &hash.Hash); err != nil {
			return nil, fmt.Errorf("hash table %s: %w", table, err)
		}
		hashes[table] = hash
	}
	return hashes, nil
}

// CompareTableHashes returns one line per table that differs between want (source) and got (restored dump).
func CompareTableHashes(want, got map[string]TableHash) []string {
	var diffs []string
	for table, w := range want {
		g, ok := got[table]
		switch {
		case !ok:
			diffs = append(diffs, fmt.Sprintf("%s: missing from the restored dump", table))
		case g != w:
			diffs = append(diffs, fmt.Sprintf("%s: source %d rows %s, restored %d rows %s",
				table, w.Rows, w.Hash, g.Rows, g.Hash))
		}
	}
	for table := range got {
		if _, ok := want[table]; !ok {
			diffs = append(diffs, fmt.Sprintf("%s: not in the source", table))
		}
	}
	sort.Strings(diffs)
	return diffs
}
