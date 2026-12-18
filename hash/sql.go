package hash

import (
	"database/sql"
	"fmt"
	"sync"

	sqlite3 "github.com/litesql/go-sqlite3"
)

// ---------------------------------------------------------------------
// SQL function implementations (sqlite3_rsync.c L848-900)
// ---------------------------------------------------------------------

// hashFunc implements the hash(X) SQL function: the 160-bit hash of
// its argument, returned as a 20-byte BLOB. Port of hashFunc
// (sqlite3_rsync.c L853-869): NULL hashes to NULL, BLOBs are hashed
// byte-for-byte and TEXT as its text bytes.
//
// The C code hashes sqlite3_value_text() for every non-BLOB type,
// which also accepts INTEGER and FLOAT arguments in their text form.
// mattn delivers those as int64/float64 and reproducing SQLite's
// value-to-text conversion is out of scope: the protocol only passes
// page data — BLOBs — to hash(), and the differential suite exercises
// only BLOB, TEXT and NULL. Numeric arguments return an error instead.
//
// TEXT is converted with its full byte length by mattn, including an
// embedded NUL byte, so this implementation matches the C text behavior.
func hashFunc(arg any) ([]byte, error) {
	if arg == nil {
		return nil, nil
	}
	if v, ok := arg.([]byte); ok && v == nil {
		return nil, nil
	}
	var cx HashContext
	HashInit(&cx, 160)
	switch v := arg.(type) {
	case []byte: // C: eType==SQLITE_BLOB
		HashUpdate(&cx, v)
	case string: // C: eType==SQLITE_TEXT
		HashUpdate(&cx, []byte(v))
	default:
		return nil, fmt.Errorf("hash: unsupported argument type %T (only TEXT and BLOB are supported)", v)
	}
	sum := HashFinal(&cx)
	return sum[:], nil
}

// agghashAggregate is the state object of the agghash(X) aggregate
// function.
//
// An aggregate function, like COUNT or SUM, is called once per input
// row and returns one value after the last row. agghash returns the
// hash of the concatenation of all its inputs: over the rows 'ab' and
// 'c' it hashes "abc".
//
// An aggregate must keep state between rows — the bytes hashed so far.
// mattn constructs one state object for each aggregation and calls Step
// for every row and Done for the final result.
//
// Port of the C aggregate context (agghashStep, agghashFinal,
// sqlite3_rsync.c L877-900). The C code allocates its context lazily
// through sqlite3_aggregate_context on the first non-NULL step, and
// its finalizer returns no result — SQL NULL — when the context was
// never allocated (empty input or all-NULL input). The started flag
// reproduces that: Done returns NULL until the first non-NULL Step.
type agghashAggregate struct {
	cx      HashContext // running hash state
	started bool        // a non-NULL argument has been stepped
}

// Step accumulates one row. Port of agghashStep (sqlite3_rsync.c
// L877-894): NULL arguments are skipped, BLOBs are hashed byte-for-byte
// and TEXT as its text bytes. Numeric arguments return an error and
// TEXT with an embedded NUL byte arrives truncated (same named gaps as
// hashFunc).
func (a *agghashAggregate) Step(arg any) error {
	if arg == nil {
		return nil
	}
	if v, ok := arg.([]byte); ok && v == nil {
		return nil
	}
	if !a.started {
		HashInit(&a.cx, 160)
		a.started = true
	}
	switch v := arg.(type) {
	case []byte: // C: eType==SQLITE_BLOB
		HashUpdate(&a.cx, v)
	case string: // C: eType==SQLITE_TEXT
		HashUpdate(&a.cx, []byte(v))
	default:
		return fmt.Errorf("agghash: unsupported argument type %T (only TEXT and BLOB are supported)", v)
	}
	return nil
}

// Done returns the aggregate value. Port of agghashFinal (sqlite3_rsync.c
// L895-900): SQL NULL when no non-NULL argument was ever stepped,
// otherwise the 20-byte hash of the concatenation.
func (a *agghashAggregate) Done() ([]byte, error) {
	if !a.started {
		return nil, nil
	}
	result := HashFinal(&a.cx)
	return result[:], nil
}

// ---------------------------------------------------------------------
// Registration (sqlite3_rsync.c L902-914)
// ---------------------------------------------------------------------

// SQLite lets an application add its own SQL functions, so that SQL
// like "SELECT hash(data) FROM sqlite_dbpage(...)" runs application
// code instead of failing with "no such function".
//
// The algorithm registers two custom SQL functions: hash and agghash.
//
// The reference C sqlite3_rsync tool registers these two functions on
// each of its connections, one by one, with sqlite3_create_function.
// The mattn driver registers functions through a connection hook.
// Register installs that hook once, before connections are opened.

var (
	registerOnce sync.Once
	registerErr  error
)

func init() {
	_ = Register()
}

// Register installs the hash and agghash SQL functions on the mattn
// "sqlite3-rsync" driver. Port of hashRegister (sqlite3_rsync.c L902-914).
func Register() error {
	registerOnce.Do(func() {
		registerErr = registerFunctions()
	})
	return registerErr
}

// registerFunctions performs the actual registration; see Register.
// Both functions take exactly one argument and are registered as
// deterministic SQLite functions.
//
// How the algorithm's SQL uses them (sqlite3_rsync.c L1467, L1481,
// L1632): the replica sends the hash of one page, the origin compares
// a received hash against one page or against a whole range of pages:
//
//	SELECT hash(data) FROM sqlite_dbpage('replica') WHERE pgno=fpg
//	SELECT hash(data)==?3 FROM sqlite_dbpage('main') WHERE pgno=?1
//	SELECT agghash(hash(data))==?3 FROM c CROSS JOIN sqlite_dbpage('main') ON pgno=n
func registerFunctions() error {
	sql.Register("sqlite3-rsync", &sqlite3.SQLiteDriver{
		ConnectHook: func(conn *sqlite3.SQLiteConn) error {
			if err := conn.RegisterFunc("hash", hashFunc, true); err != nil {
				return err
			}
			return conn.RegisterAggregator("agghash", func() *agghashAggregate {
				return &agghashAggregate{}
			}, true)
		},
	})
	return nil
}
