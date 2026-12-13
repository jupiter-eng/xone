package e2e

// xgorm.InTx against a real PostgreSQL and MySQL: what the unit tests (xgorm/tx_test.go) check by
// the statements a fake pool receives is checked here by what the database kept.
//
// One configuration holds every instance the cases need: the two databases as configured by
// default, the same two with PrepareStmt on (GORM then runs the transaction through its own
// prepared-statement wrapper), the two with a single connection, and a PG one with a short
// IdleInTxTimeout.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"github.com/jupiter-eng/xone/e2e/harness"
	"github.com/jupiter-eng/xone/xerror"
	"github.com/jupiter-eng/xone/xgorm"
	"github.com/jupiter-eng/xone/xonetest"
)

var errTxBusiness = errors.New("out of stock")

// txIsPG says which database an instance of this file's configuration is on
func txIsPG(instance string) bool { return strings.HasPrefix(instance, "pg") }

// txTable creates a table of its own on the instance and drops it when the test ends
func txTable(t *testing.T, instance string) string {
	t.Helper()
	table := "xone_e2e_tx_" + harness.NewID()
	if err := xgorm.C(instance).Exec("CREATE TABLE " + table + " (name VARCHAR(64) NOT NULL)").Error; err != nil {
		t.Fatalf("create %s: %v", table, err)
	}
	t.Cleanup(func() { xgorm.C(instance).Exec("DROP TABLE " + table) })
	return table
}

// txInsert is a DAO written the ordinary way: CWithCtx, nothing about transactions
func txInsert(ctx context.Context, instance, table, name string) error {
	return xgorm.CWithCtx(ctx, instance).Exec("INSERT INTO "+table+" (name) VALUES (?)", name).Error
}

// txNames is what the database kept, read through the pool (committed rows only)
func txNames(t *testing.T, instance, table string) []string {
	t.Helper()
	out := []string{}
	if err := xgorm.C(instance).Raw("SELECT name FROM " + table + " ORDER BY name").Scan(&out).Error; err != nil {
		t.Fatalf("read %s: %v", table, err)
	}
	return out
}

func wantNames(t *testing.T, instance, table string, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if got := txNames(t, instance, table); !slices.Equal(got, want) {
		t.Fatalf("%s kept %v, want %v", instance, got, want)
	}
}

func TestGormInTx(t *testing.T) {
	harness.Require(t)
	pg, my := harness.PGDSN(harness.PGAddr()), harness.MySQLDSN(harness.MySQLAddr())
	xonetest.UseConfigYAML(t, fmt.Sprintf(`XGorm:
  Clients:
    pg:     {DSN: %[1]q, Trace: false}
    mysql:  {Driver: mysql, DSN: %[2]q, Trace: false}
    pgprep: {DSN: %[1]q, Trace: false, PrepareStmt: true}
    myprep: {Driver: mysql, DSN: %[2]q, Trace: false, PrepareStmt: true}
    pg1:    {DSN: %[1]q, Trace: false, MaxOpenConns: 1, MaxIdleConns: 1}
    my1:    {Driver: mysql, DSN: %[2]q, Trace: false, MaxOpenConns: 1, MaxIdleConns: 1}
    pgidle: {DSN: %[1]q, Trace: false, Postgres: {IdleInTxTimeout: 300ms}}
`, pg, my))
	xonetest.StartHooks(t)

	for _, db := range []string{"pg", "mysql", "pgprep", "myprep"} {
		t.Run(db, func(t *testing.T) { txCommonCases(t, db) })
	}
	for _, db := range []string{"pg", "mysql"} {
		t.Run(db, func(t *testing.T) { txTimeoutCases(t, db) })
	}
	for _, db := range []string{"pg1", "my1"} {
		t.Run(db, func(t *testing.T) { txSingleConnectionCases(t, db) })
	}
	t.Run("pg", txPGOnlyCases)

	t.Run("a transaction on one instance leaves the other out", func(t *testing.T) {
		pgTable, myTable := txTable(t, "pg"), txTable(t, "mysql")
		err := xgorm.InTx(context.Background(), func(ctx context.Context) error {
			if err := txInsert(ctx, "pg", pgTable, "a"); err != nil {
				return err
			}
			if err := txInsert(ctx, "mysql", myTable, "b"); err != nil { // not in pg's transaction
				return err
			}
			return errTxBusiness
		}, "pg")
		if !errors.Is(err, errTxBusiness) {
			t.Fatalf("err = %v", err)
		}
		wantNames(t, "pg", pgTable)
		wantNames(t, "mysql", myTable, "b")
	})
}

// txCommonCases are the cases every instance has to pass, PrepareStmt or not
func txCommonCases(t *testing.T, db string) {
	t.Run("nil commits and an error rolls back", func(t *testing.T) {
		table := txTable(t, db)
		if err := xgorm.InTx(context.Background(), func(ctx context.Context) error {
			if err := txInsert(ctx, db, table, "a"); err != nil {
				return err
			}
			return txInsert(ctx, db, table, "b")
		}, db); err != nil {
			t.Fatal(err)
		}
		err := xgorm.InTx(context.Background(), func(ctx context.Context) error {
			if err := txInsert(ctx, db, table, "c"); err != nil {
				return err
			}
			wantNames(t, db, table, "a", "b") // c is not visible outside the transaction yet
			return errTxBusiness
		}, db)
		if err != errTxBusiness { //nolint:errorlint // returned as it is
			t.Fatalf("err = %v, want the business error itself", err)
		}
		wantNames(t, db, table, "a", "b")
	})

	t.Run("GORM's own Create, with its default transaction on, takes part", func(t *testing.T) {
		// SkipDefaultTransaction is false by default: GORM wraps each Create in a transaction of
		// its own -- unless it is already in one, which is what has to happen here
		table := txTable(t, db)
		err := xgorm.InTx(context.Background(), func(ctx context.Context) error {
			if err := xgorm.CWithCtx(ctx, db).Table(table).Create(map[string]any{"name": "orm"}).Error; err != nil {
				return err
			}
			return errTxBusiness
		}, db)
		if !errors.Is(err, errTxBusiness) {
			t.Fatalf("err = %v", err)
		}
		wantNames(t, db, table)
	})

	t.Run("a nested InTx joins and goes down with the outer transaction", func(t *testing.T) {
		table := txTable(t, db)
		err := xgorm.InTx(context.Background(), func(ctx context.Context) error {
			if err := xgorm.InTx(ctx, func(ctx context.Context) error {
				return txInsert(ctx, db, table, "inner")
			}, db); err != nil {
				return err
			}
			wantNames(t, db, table) // the inner InTx returned, nothing is committed yet
			return errTxBusiness
		}, db)
		if !errors.Is(err, errTxBusiness) {
			t.Fatalf("err = %v", err)
		}
		wantNames(t, db, table)
	})

	t.Run("a panic rolls back and reaches the caller", func(t *testing.T) {
		table := txTable(t, db)
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			_ = xgorm.InTx(context.Background(), func(ctx context.Context) error {
				if err := txInsert(ctx, db, table, "a"); err != nil {
					t.Error(err)
				}
				panic("bug")
			}, db)
		}()
		if recovered != "bug" {
			t.Fatalf("recovered %v", recovered)
		}
		wantNames(t, db, table)
	})

	t.Run("GORM's nested Transaction is a savepoint that covers the DAOs inside it", func(t *testing.T) {
		table := txTable(t, db)
		err := xgorm.InTx(context.Background(), func(ctx context.Context) error {
			if err := txInsert(ctx, db, table, "outer"); err != nil {
				return err
			}
			if err := xgorm.CWithCtx(ctx, db).Transaction(func(*gorm.DB) error {
				return txInsert(ctx, db, table, "kept") // a savepoint that succeeds
			}); err != nil {
				return err
			}
			spErr := xgorm.CWithCtx(ctx, db).Transaction(func(*gorm.DB) error {
				if err := txInsert(ctx, db, table, "undone"); err != nil {
					return err
				}
				return errTxBusiness
			})
			if !errors.Is(spErr, errTxBusiness) {
				t.Fatalf("savepoint err = %v", spErr)
			}
			return nil
		}, db)
		if err != nil {
			t.Fatal(err)
		}
		wantNames(t, db, table, "kept", "outer")
	})

	t.Run("a failed statement the fn swallows", func(t *testing.T) {
		// PG aborts the whole transaction on any error: every later statement fails and the commit
		// turns into a rollback, which InTx has to report rather than return nil.
		// MySQL keeps the transaction going and commits what succeeded.
		table := txTable(t, db)
		var afterErr error
		err := xgorm.InTx(context.Background(), func(ctx context.Context) error {
			if err := txInsert(ctx, db, table, "before"); err != nil {
				return err
			}
			if xgorm.CWithCtx(ctx, db).Exec("INSERT INTO xone_e2e_no_such_table VALUES (1)").Error == nil {
				t.Fatal("the bad statement succeeded")
			}
			afterErr = txInsert(ctx, db, table, "after")
			return nil
		}, db)
		t.Logf("numbers: %s: the statement after a failed one: %v; InTx: %v", db, afterErr, err)
		if txIsPG(db) {
			var pe *pgconn.PgError
			if !errors.As(afterErr, &pe) || pe.Code != "25P02" {
				t.Fatalf("PG: want in_failed_sql_transaction (25P02) after the failure, got %v", afterErr)
			}
			var xe *xerror.Error
			if !errors.As(err, &xe) || xe.Op != "execute" {
				t.Fatalf("PG: the commit is a rollback and InTx must say so, got %v", err)
			}
			wantNames(t, db, table)
			return
		}
		if afterErr != nil || err != nil {
			t.Fatalf("MySQL: the transaction goes on, got after=%v InTx=%v", afterErr, err)
		}
		wantNames(t, db, table, "after", "before")
	})

	t.Run("a savepoint around a failing statement keeps the transaction usable", func(t *testing.T) {
		table := txTable(t, db)
		err := xgorm.InTx(context.Background(), func(ctx context.Context) error {
			if err := txInsert(ctx, db, table, "before"); err != nil {
				return err
			}
			spErr := xgorm.CWithCtx(ctx, db).Transaction(func(*gorm.DB) error {
				return xgorm.CWithCtx(ctx, db).Exec("INSERT INTO xone_e2e_no_such_table VALUES (1)").Error
			})
			if spErr == nil {
				t.Fatal("the bad statement succeeded")
			}
			return txInsert(ctx, db, table, "after")
		}, db)
		if err != nil {
			t.Fatal(err)
		}
		wantNames(t, db, table, "after", "before")
	})

	t.Run("the ctx being canceled before the commit rolls back", func(t *testing.T) {
		table := txTable(t, db)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		err := xgorm.InTx(ctx, func(ctx context.Context) error {
			if err := txInsert(ctx, db, table, "a"); err != nil {
				return err
			}
			cancel() // the request went away while fn was finishing
			return nil
		}, db)
		t.Logf("numbers: %s: commit after the ctx was canceled: %v", db, err)
		if err == nil {
			t.Fatal("InTx returned nil although nothing could be committed")
		}
		wantNames(t, db, table)
	})

	t.Run("an already canceled ctx does not run fn", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		called := false
		err := xgorm.InTx(ctx, func(context.Context) error { called = true; return nil }, db)
		if called || !errors.Is(err, context.Canceled) {
			t.Fatalf("called=%v err=%v, want fn skipped and context.Canceled", called, err)
		}
	})

	t.Run("a ctx kept past InTx writes through the pool", func(t *testing.T) {
		table := txTable(t, db)
		var kept context.Context
		if err := xgorm.InTx(context.Background(), func(ctx context.Context) error {
			kept = context.WithoutCancel(ctx)
			return nil
		}, db); err != nil {
			t.Fatal(err)
		}
		if err := txInsert(kept, db, table, "late"); err != nil {
			t.Fatalf("a write after the transaction ended must go to the pool, got %v", err)
		}
		wantNames(t, db, table, "late")
	})

	t.Run("concurrent callers each get a transaction of their own", func(t *testing.T) {
		table := txTable(t, db)
		const n = 16
		var wg sync.WaitGroup
		errs := make([]error, n)
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = xgorm.InTx(context.Background(), func(ctx context.Context) error {
					for _, part := range []string{"a", "b"} {
						if err := txInsert(ctx, db, table, fmt.Sprintf("%02d%s", i, part)); err != nil {
							return err
						}
					}
					if i%2 == 1 {
						return errTxBusiness
					}
					return nil
				}, db)
			}()
		}
		wg.Wait()
		var want []string
		for i := range n {
			if i%2 == 0 {
				if errs[i] != nil {
					t.Fatalf("caller %d: %v", i, errs[i])
				}
				want = append(want, fmt.Sprintf("%02da", i), fmt.Sprintf("%02db", i))
			} else if !errors.Is(errs[i], errTxBusiness) {
				t.Fatalf("caller %d: %v", i, errs[i])
			}
		}
		wantNames(t, db, table, want...)
	})
}

// txTimeoutCases measure what a deadline inside the transaction does
func txTimeoutCases(t *testing.T, db string) {
	sleepSQL := map[string]string{"pg": "SELECT pg_sleep(3)", "mysql": "SELECT SLEEP(3)"}[db]

	t.Run("a deadline set inside the transaction applies to the statement", func(t *testing.T) {
		table := txTable(t, db)
		var elapsed time.Duration
		var stmtErr error
		start := time.Now()
		err := xgorm.InTx(context.Background(), func(ctx context.Context) error {
			if err := txInsert(ctx, db, table, "a"); err != nil {
				return err
			}
			short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
			defer cancel()
			s := time.Now()
			stmtErr = xgorm.CWithCtx(short, db).Exec(sleepSQL).Error
			elapsed = time.Since(s)
			return stmtErr
		}, db)
		total := time.Since(start)
		t.Logf("numbers: %s: a 3s sleep under a 200ms deadline returned after %v (%v); InTx returned after %v",
			db, elapsed.Round(time.Millisecond), stmtErr, total.Round(time.Millisecond))
		if stmtErr == nil || elapsed > time.Second || total > 2*time.Second {
			t.Fatalf("the deadline did not reach the statement: err=%v after %v, InTx after %v", stmtErr, elapsed, total)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("InTx must return the statement's error, got %v", err)
		}
		wantNames(t, db, table) // rolled back, and the pool still serves
	})
}

// txSingleConnectionCases: with one connection in the pool, everything inside InTx has to run on
// the transaction's own connection, or it waits for itself
func txSingleConnectionCases(t *testing.T, db string) {
	t.Run("nested calls and savepoints need no second connection", func(t *testing.T) {
		table := txTable(t, db)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second) // a deadlock fails here instead of hanging
		defer cancel()
		err := xgorm.InTx(ctx, func(ctx context.Context) error {
			if err := txInsert(ctx, db, table, "a"); err != nil {
				return err
			}
			if err := xgorm.InTx(ctx, func(ctx context.Context) error { return txInsert(ctx, db, table, "b") }, db); err != nil {
				return err
			}
			return xgorm.CWithCtx(ctx, db).Transaction(func(*gorm.DB) error { return txInsert(ctx, db, table, "c") })
		}, db)
		if err != nil {
			t.Fatal(err)
		}
		wantNames(t, db, table, "a", "b", "c")
	})

	t.Run("C() inside a transaction needs a second connection and waits for one", func(t *testing.T) {
		// The documented way out of a transaction is the pool, and the pool's only connection is
		// the transaction's: it waits until its own ctx gives up
		err := xgorm.InTx(context.Background(), func(ctx context.Context) error {
			short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
			defer cancel()
			start := time.Now()
			err := xgorm.C(db).WithContext(short).Exec("SELECT 1").Error
			t.Logf("numbers: %s: C() inside InTx with MaxOpenConns 1 returned after %v: %v", db, time.Since(start).Round(time.Millisecond), err)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("want it to wait for the busy connection until the deadline, got %v", err)
			}
			return nil
		}, db)
		if err != nil {
			t.Fatal(err)
		}
	})
}

// txPGOnlyCases cover what only PostgreSQL can do: fail at the commit, and end an idle transaction
func txPGOnlyCases(t *testing.T) {
	t.Run("a constraint checked at the commit is an xgorm error carrying the PG error", func(t *testing.T) {
		table := "xone_e2e_tx_" + harness.NewID()
		if err := xgorm.C("pg").Exec("CREATE TABLE " + table + " (id INT UNIQUE DEFERRABLE INITIALLY DEFERRED)").Error; err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { xgorm.C("pg").Exec("DROP TABLE " + table) })
		err := xgorm.InTx(context.Background(), func(ctx context.Context) error {
			for range 2 { // both succeed: the check waits for the commit
				if err := xgorm.CWithCtx(ctx, "pg").Exec("INSERT INTO " + table + " VALUES (1)").Error; err != nil {
					return err
				}
			}
			return nil
		}, "pg")
		t.Logf("numbers: pg: a deferred unique violation: %v", err)
		var xe *xerror.Error
		var pe *pgconn.PgError
		if !errors.As(err, &xe) || xe.Op != "execute" || !errors.As(err, &pe) || pe.Code != "23505" {
			t.Fatalf("want an xgorm execute error wrapping unique_violation (23505), got %v", err)
		}
		var n int64
		xgorm.C("pg").Raw("SELECT COUNT(*) FROM " + table).Scan(&n)
		if n != 0 {
			t.Fatalf("%d rows kept, want none", n)
		}
	})

	t.Run("IdleInTxTimeout ends a transaction left idle and InTx reports it", func(t *testing.T) {
		table := txTable(t, "pgidle")
		err := xgorm.InTx(context.Background(), func(ctx context.Context) error {
			if err := txInsert(ctx, "pgidle", table, "a"); err != nil {
				return err
			}
			time.Sleep(time.Second) // past the 300ms the server allows
			return nil
		}, "pgidle")
		t.Logf("numbers: pg: a transaction idle for 1s under IdleInTxTimeout 300ms: %v", err)
		if err == nil {
			t.Fatal("InTx returned nil although the server ended the transaction")
		}
		wantNames(t, "pgidle", table)
	})
}
