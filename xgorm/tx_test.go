package xgorm

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/jupiter-eng/xone/xerror"
)

// The transaction tests run GORM's own Transaction / SavePoint code against a fake connection pool
// that writes down what reaches it, so they need no database. What a real PostgreSQL and MySQL do
// with those statements is measured in e2e/gorm_tx_test.go.

// sqlLog is every statement that reached a fake pool, in order, with the ctx it was sent with and
// the transaction it was sent in (nil on the pool)
type sqlLog struct {
	mu   sync.Mutex
	got  []string
	ctxs []context.Context
	txs  []*fakeTx
}

func (l *sqlLog) add(ctx context.Context, tx *fakeTx, s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.got = append(l.got, s)
	l.ctxs = append(l.ctxs, ctx)
	l.txs = append(l.txs, tx)
}

func (l *sqlLog) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.got)
}

var errNotFaked = errors.New("not faked")

// fakePool is a gorm.ConnPool and a gorm.ConnPoolBeginner: statements on it are written as pool:,
// statements in a transaction it began as tx:
type fakePool struct {
	log       *sqlLog
	beginErr  error
	commitErr error
}

func (p *fakePool) PrepareContext(context.Context, string) (*sql.Stmt, error) {
	return nil, errNotFaked
}
func (p *fakePool) ExecContext(ctx context.Context, q string, _ ...any) (sql.Result, error) {
	p.log.add(ctx, nil, "pool: "+q)
	return driver.RowsAffected(1), nil
}
func (p *fakePool) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, errNotFaked
}
func (p *fakePool) QueryRowContext(context.Context, string, ...any) *sql.Row { return nil }

func (p *fakePool) BeginTx(ctx context.Context, _ *sql.TxOptions) (gorm.ConnPool, error) {
	if err := ctx.Err(); err != nil { // as database/sql's BeginTx does
		return nil, err
	}
	if p.beginErr != nil {
		return nil, p.beginErr
	}
	tx := &fakeTx{p: p}
	p.log.add(ctx, tx, "BEGIN")
	return tx, nil
}

type fakeTx struct{ p *fakePool }

func (t *fakeTx) PrepareContext(context.Context, string) (*sql.Stmt, error) {
	return nil, errNotFaked
}
func (t *fakeTx) ExecContext(ctx context.Context, q string, _ ...any) (sql.Result, error) {
	t.p.log.add(ctx, t, "tx: "+q)
	return driver.RowsAffected(1), nil
}
func (t *fakeTx) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, errNotFaked
}
func (t *fakeTx) QueryRowContext(context.Context, string, ...any) *sql.Row { return nil }
func (t *fakeTx) Commit() error {
	t.p.log.add(nil, t, "COMMIT")
	return t.p.commitErr
}
func (t *fakeTx) Rollback() error {
	t.p.log.add(nil, t, "ROLLBACK")
	return nil
}

// fakeDB opens a GORM instance on a fake pool; the postgres dialector is only there for its
// SAVEPOINT spelling and opens no connection when given Conn
func fakeDB(t *testing.T, p *fakePool) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: p}),
		&gorm.Config{DisableAutomaticPing: true, SkipDefaultTransaction: true, Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// withFakeClients publishes one fake-pool instance per name and returns their pools
func withFakeClients(t *testing.T, names ...string) map[string]*fakePool {
	t.Helper()
	pools, dbs := map[string]*fakePool{}, map[string]*gorm.DB{}
	for _, n := range names {
		pools[n] = &fakePool{log: &sqlLog{}}
		dbs[n] = fakeDB(t, pools[n])
	}
	withClients(t, dbs)
	return pools
}

func fakeDefault(t *testing.T) *fakePool { return withFakeClients(t, DefaultName)[DefaultName] }

func exec(t *testing.T, ctx context.Context, q string, name ...string) {
	t.Helper()
	if err := CWithCtx(ctx, name...).Exec(q).Error; err != nil {
		t.Errorf("exec %q: %v", q, err)
	}
}

func wantLines(t *testing.T, l *sqlLog, want ...string) {
	t.Helper()
	if got := l.lines(); !slices.Equal(got, want) {
		t.Fatalf("statements:\n got  %q\n want %q", got, want)
	}
}

// mustPanic runs f and returns what it panicked with, failing when it did not panic
func mustPanic(t *testing.T, f func()) (r any) {
	t.Helper()
	defer func() {
		if r = recover(); r == nil {
			t.Fatal("the panic must reach the caller")
		}
	}()
	f()
	return nil
}

var errBusiness = errors.New("out of stock")

// ---- commit and roll back ----

func TestInTx_CommitsWhenFnReturnsNil(t *testing.T) {
	p := fakeDefault(t)
	err := InTx(context.Background(), func(ctx context.Context) error {
		exec(t, ctx, "INSERT a")
		exec(t, ctx, "INSERT b")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, p.log, "BEGIN", "tx: INSERT a", "tx: INSERT b", "COMMIT")
}

func TestInTx_CommitsAnEmptyTransaction(t *testing.T) {
	p := fakeDefault(t)
	if err := InTx(context.Background(), func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	wantLines(t, p.log, "BEGIN", "COMMIT")
}

func TestInTx_RollsBackAndReturnsTheFnErrorUnwrapped(t *testing.T) {
	// A business error has to come back as it is: errors.Is works through a wrap too, but a
	// caller comparing with == or showing err.Error() to a user must not find xgorm's frame on it
	p := fakeDefault(t)
	err := InTx(context.Background(), func(ctx context.Context) error {
		exec(t, ctx, "UPDATE stock")
		return errBusiness
	})
	if err != errBusiness { //nolint:errorlint // identity is the point
		t.Fatalf("err = %v, want errBusiness itself", err)
	}
	wantLines(t, p.log, "BEGIN", "tx: UPDATE stock", "ROLLBACK")
}

func TestInTx_AWrappedFnErrorIsReturnedAsTheSameValue(t *testing.T) {
	fakeDefault(t)
	wrapped := fmt.Errorf("place order 42: %w", errBusiness)
	err := InTx(context.Background(), func(context.Context) error { return wrapped })
	if err != wrapped || !errors.Is(err, errBusiness) { //nolint:errorlint // identity is the point
		t.Fatalf("err = %v, want the caller's own wrap, untouched", err)
	}
	var xe *xerror.Error
	if errors.As(err, &xe) {
		t.Fatalf("a business error must not carry an xgorm frame: %v", err)
	}
}

func TestInTx_PanicRollsBackAndPanicsOn(t *testing.T) {
	p := fakeDefault(t)
	var txCtx context.Context
	r := mustPanic(t, func() {
		_ = InTx(context.Background(), func(ctx context.Context) error {
			txCtx = ctx
			exec(t, ctx, "INSERT a")
			panic("bug")
		})
	})
	if r != "bug" {
		t.Fatalf("recovered %v, want the original panic value", r)
	}
	exec(t, txCtx, "INSERT later") // the transaction is gone; the ctx it left behind is the pool's
	wantLines(t, p.log, "BEGIN", "tx: INSERT a", "ROLLBACK", "pool: INSERT later")
}

func TestInTx_PanicWithAnErrorValueKeepsTheValue(t *testing.T) {
	p := fakeDefault(t)
	r := mustPanic(t, func() {
		_ = InTx(context.Background(), func(context.Context) error { panic(errBusiness) })
	})
	if r != errBusiness { //nolint:errorlint // identity is the point
		t.Fatalf("recovered %v, want errBusiness", r)
	}
	wantLines(t, p.log, "BEGIN", "ROLLBACK")
}

// ---- joining ----

func TestInTx_NestedCallJoinsTheOuterTransaction(t *testing.T) {
	p := fakeDefault(t)
	err := InTx(context.Background(), func(ctx context.Context) error {
		exec(t, ctx, "INSERT outer")
		if err := InTx(ctx, func(ctx context.Context) error {
			exec(t, ctx, "INSERT inner")
			return nil
		}); err != nil {
			return err
		}
		return errBusiness
	})
	if !errors.Is(err, errBusiness) {
		t.Fatalf("err = %v", err)
	}
	// One BEGIN and one ROLLBACK: the inner write went down with the outer transaction
	wantLines(t, p.log, "BEGIN", "tx: INSERT outer", "tx: INSERT inner", "ROLLBACK")
}

func TestInTx_ThreeLevelsDeepIsStillOneTransaction(t *testing.T) {
	p := fakeDefault(t)
	err := InTx(context.Background(), func(ctx context.Context) error {
		exec(t, ctx, "INSERT 1")
		return InTx(ctx, func(ctx context.Context) error {
			exec(t, ctx, "INSERT 2")
			return InTx(ctx, func(ctx context.Context) error {
				exec(t, ctx, "INSERT 3")
				return nil
			})
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, p.log, "BEGIN", "tx: INSERT 1", "tx: INSERT 2", "tx: INSERT 3", "COMMIT")
}

func TestInTx_JoinedCommitIsNotACommit(t *testing.T) {
	// The inner InTx returning nil only means "fn succeeded": nothing has reached the database
	// until the outermost one commits
	p := fakeDefault(t)
	_ = InTx(context.Background(), func(ctx context.Context) error {
		_ = InTx(ctx, func(ctx context.Context) error { exec(t, ctx, "INSERT inner"); return nil })
		if slices.Contains(p.log.lines(), "COMMIT") {
			t.Fatal("the joined InTx committed on its own")
		}
		return nil
	})
	wantLines(t, p.log, "BEGIN", "tx: INSERT inner", "COMMIT")
}

func TestInTx_JoinedErrorPropagatedRollsBackEverything(t *testing.T) {
	p := fakeDefault(t)
	err := InTx(context.Background(), func(ctx context.Context) error {
		exec(t, ctx, "INSERT outer")
		return InTx(ctx, func(ctx context.Context) error {
			exec(t, ctx, "INSERT inner")
			return errBusiness
		})
	})
	if err != errBusiness { //nolint:errorlint // identity is the point
		t.Fatalf("err = %v", err)
	}
	wantLines(t, p.log, "BEGIN", "tx: INSERT outer", "tx: INSERT inner", "ROLLBACK")
}

func TestInTx_JoinedErrorSwallowedByTheOuterFnStillCommits(t *testing.T) {
	// REQUIRED as written: a joined InTx is fn(ctx) and nothing more. It does not mark the outer
	// transaction rollback-only; the outer fn decides
	p := fakeDefault(t)
	err := InTx(context.Background(), func(ctx context.Context) error {
		exec(t, ctx, "INSERT outer")
		if err := InTx(ctx, func(context.Context) error { return errBusiness }); !errors.Is(err, errBusiness) {
			t.Fatalf("the joined InTx must hand its error back, got %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, p.log, "BEGIN", "tx: INSERT outer", "COMMIT")
}

func TestInTx_PanicInAJoinedCallRollsBackOnce(t *testing.T) {
	p := fakeDefault(t)
	mustPanic(t, func() {
		_ = InTx(context.Background(), func(ctx context.Context) error {
			exec(t, ctx, "INSERT outer")
			return InTx(ctx, func(context.Context) error { panic("bug") })
		})
	})
	wantLines(t, p.log, "BEGIN", "tx: INSERT outer", "ROLLBACK")
}

// ---- which connection CWithCtx hands out ----

func TestCWithCtx_OutsideInTxIsThePool(t *testing.T) {
	p := fakeDefault(t)
	exec(t, context.Background(), "SELECT 1")
	wantLines(t, p.log, "pool: SELECT 1")
}

func TestC_InsideInTxIsStillThePool(t *testing.T) {
	// C takes no ctx and cannot know about the transaction: it is the documented way out of one
	p := fakeDefault(t)
	_ = InTx(context.Background(), func(ctx context.Context) error {
		if err := C().WithContext(ctx).Exec("INSERT audit").Error; err != nil {
			t.Fatal(err)
		}
		return errBusiness
	})
	wantLines(t, p.log, "BEGIN", "pool: INSERT audit", "ROLLBACK")
}

func TestCWithCtx_InsideInTxBindsTheCallersCtx(t *testing.T) {
	// The transaction is bound to the ctx it is asked with, not the one InTx began with: a deadline
	// or a span set further down has to reach the statement
	type marker struct{}
	p := fakeDefault(t)
	_ = InTx(context.Background(), func(ctx context.Context) error {
		exec(t, context.WithValue(ctx, marker{}, "inner"), "INSERT a")
		return nil
	})
	if got := p.log.lines()[1]; got != "tx: INSERT a" {
		t.Fatalf("statement = %q, want it inside the transaction", got)
	}
	if v, _ := p.log.ctxs[1].Value(marker{}).(string); v != "inner" {
		t.Fatal("the statement ran on the ctx InTx began with, not the one CWithCtx was given")
	}
}

func TestCWithCtx_AfterInTxReturnsTheCtxIsThePoolAgain(t *testing.T) {
	// Work handed the callback's ctx and run later (a context.WithoutCancel copy, say) would
	// otherwise get a finished transaction and fail with "already been committed"
	p := fakeDefault(t)
	var txCtx context.Context
	_ = InTx(context.Background(), func(ctx context.Context) error {
		txCtx = context.WithoutCancel(ctx)
		return nil
	})
	exec(t, txCtx, "INSERT late")
	_ = InTx(txCtx, func(ctx context.Context) error { // a new transaction, not a join of the finished one
		exec(t, ctx, "INSERT again")
		return nil
	})
	wantLines(t, p.log, "BEGIN", "COMMIT", "pool: INSERT late", "BEGIN", "tx: INSERT again", "COMMIT")
}

func TestCWithCtx_AGoroutineOutlivingInTxMovesToThePool(t *testing.T) {
	// The flag is set by InTx's goroutine and read by another: run with -race, this is the case
	// that has the race detector look at it
	p := fakeDefault(t)
	ended, done := make(chan struct{}), make(chan struct{})
	_ = InTx(context.Background(), func(ctx context.Context) error {
		go func() {
			defer close(done)
			<-ended
			exec(t, ctx, "INSERT async")
		}()
		return nil
	})
	close(ended)
	<-done
	wantLines(t, p.log, "BEGIN", "COMMIT", "pool: INSERT async")
}

// ---- several instances, several goroutines ----

func TestInTx_InstancesHaveSeparateTransactions(t *testing.T) {
	pools := withFakeClients(t, DefaultName, "report")
	err := InTx(context.Background(), func(ctx context.Context) error {
		exec(t, ctx, "INSERT order")
		exec(t, ctx, "INSERT outside", "report") // report is not in default's transaction
		return InTx(ctx, func(ctx context.Context) error {
			exec(t, ctx, "INSERT inside", "report")
			exec(t, ctx, "INSERT order2") // default's transaction is still the one in ctx
			return nil
		}, "report")
	})
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, pools[DefaultName].log, "BEGIN", "tx: INSERT order", "tx: INSERT order2", "COMMIT")
	wantLines(t, pools["report"].log, "pool: INSERT outside", "BEGIN", "tx: INSERT inside", "COMMIT")
}

func TestInTx_AFailedInnerInstanceLeavesTheOuterOneToDecide(t *testing.T) {
	pools := withFakeClients(t, DefaultName, "report")
	err := InTx(context.Background(), func(ctx context.Context) error {
		exec(t, ctx, "INSERT order")
		if err := InTx(ctx, func(ctx context.Context) error {
			exec(t, ctx, "INSERT stat", "report")
			return errBusiness
		}, "report"); !errors.Is(err, errBusiness) {
			t.Fatalf("report err = %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, pools[DefaultName].log, "BEGIN", "tx: INSERT order", "COMMIT")
	wantLines(t, pools["report"].log, "BEGIN", "tx: INSERT stat", "ROLLBACK")
}

func TestInTx_ConcurrentCallersEachGetTheirOwnTransaction(t *testing.T) {
	type who struct{}
	p := fakeDefault(t)
	const n = 32
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := context.WithValue(context.Background(), who{}, i)
			_ = InTx(ctx, func(ctx context.Context) error {
				exec(t, ctx, "INSERT a")
				exec(t, ctx, "INSERT b")
				if i%2 == 1 {
					return errBusiness
				}
				return nil
			})
		}()
	}
	wg.Wait()

	// Every caller's statements went into one transaction of its own, and that transaction ended
	// the way its fn said
	p.log.mu.Lock()
	defer p.log.mu.Unlock()
	txOf := map[int]*fakeTx{}
	ends := map[*fakeTx][]string{}
	for k, line := range p.log.got {
		tx := p.log.txs[k]
		if tx == nil {
			t.Fatalf("%q ran on the pool", line)
		}
		if line == "COMMIT" || line == "ROLLBACK" {
			ends[tx] = append(ends[tx], line)
			continue
		}
		if line == "BEGIN" {
			continue
		}
		i := p.log.ctxs[k].Value(who{}).(int)
		if prev, ok := txOf[i]; ok && prev != tx {
			t.Fatalf("caller %d wrote in two transactions", i)
		}
		txOf[i] = tx
	}
	seen := map[*fakeTx]bool{}
	for i := range n {
		tx := txOf[i]
		if tx == nil || seen[tx] {
			t.Fatalf("caller %d did not get a transaction of its own", i)
		}
		seen[tx] = true
		want := "COMMIT"
		if i%2 == 1 {
			want = "ROLLBACK"
		}
		if !slices.Equal(ends[tx], []string{want}) {
			t.Fatalf("caller %d ended with %v, want [%s]", i, ends[tx], want)
		}
	}
}

// ---- savepoints ----

func TestInTx_GORMsNestedTransactionIsASavepointForTheDAOsToo(t *testing.T) {
	// No InSavepoint is offered: GORM's own Transaction on the transaction makes a savepoint, and
	// a DAO inside it that writes through CWithCtx(ctx) is on the same connection after SAVEPOINT
	p := fakeDefault(t)
	err := InTx(context.Background(), func(ctx context.Context) error {
		exec(t, ctx, "INSERT outer")
		err := CWithCtx(ctx).Transaction(func(*gorm.DB) error {
			exec(t, ctx, "INSERT inner")
			return errBusiness
		})
		if !errors.Is(err, errBusiness) {
			t.Fatalf("savepoint err = %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got := p.log.lines()
	if len(got) != 6 || !strings.HasPrefix(got[2], "tx: SAVEPOINT ") || got[3] != "tx: INSERT inner" ||
		!strings.HasPrefix(got[4], "tx: ROLLBACK TO SAVEPOINT ") || got[5] != "COMMIT" {
		t.Fatalf("statements = %q, want BEGIN, outer, SAVEPOINT, inner, ROLLBACK TO SAVEPOINT, COMMIT", got)
	}
}

func TestInTx_ASavepointThatSucceedsKeepsItsWrites(t *testing.T) {
	p := fakeDefault(t)
	err := InTx(context.Background(), func(ctx context.Context) error {
		return CWithCtx(ctx).Transaction(func(*gorm.DB) error {
			exec(t, ctx, "INSERT inner")
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range p.log.lines() {
		if strings.Contains(l, "ROLLBACK") {
			t.Fatalf("statements = %q: nothing may be rolled back", p.log.lines())
		}
	}
	if got := p.log.lines(); got[len(got)-1] != "COMMIT" {
		t.Fatalf("statements = %q, want it to end in COMMIT", got)
	}
}

// ---- failures of the transaction itself ----

func TestInTx_BeginFailureIsAnXgormErrorAndSkipsFn(t *testing.T) {
	cause := errors.New("connection reset")
	p := fakeDefault(t)
	p.beginErr = cause
	called := false
	err := InTx(context.Background(), func(context.Context) error { called = true; return nil })
	if called {
		t.Error("fn must not run when the transaction cannot begin")
	}
	assertOneFrame(t, err, "xgorm", "execute")
	if !errors.Is(err, cause) || !strings.Contains(err.Error(), "instance default") {
		t.Errorf("err = %v, want the cause and the instance name", err)
	}
	wantLines(t, p.log) // no COMMIT, no ROLLBACK
}

func TestInTx_ACanceledCtxDoesNotBegin(t *testing.T) {
	// The caller's ctx reaches BEGIN: a request that has already gone away opens no transaction
	p := fakeDefault(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	err := InTx(ctx, func(context.Context) error { called = true; return nil })
	if called || !errors.Is(err, context.Canceled) {
		t.Fatalf("called=%v err=%v, want fn skipped and context.Canceled", called, err)
	}
	assertOneFrame(t, err, "xgorm", "execute")
	wantLines(t, p.log)
}

func TestInTx_CommitFailureIsAnXgormErrorAndEndsTheTransaction(t *testing.T) {
	cause := errors.New("could not serialize access")
	p := fakeDefault(t)
	p.commitErr = cause
	var txCtx context.Context
	err := InTx(context.Background(), func(ctx context.Context) error {
		txCtx = ctx
		exec(t, ctx, "INSERT a")
		return nil
	}, "default")
	assertOneFrame(t, err, "xgorm", "execute")
	if !errors.Is(err, cause) {
		t.Errorf("err = %v, want the commit failure", err)
	}
	exec(t, txCtx, "INSERT after") // the failed transaction is not handed out again
	// GORM rolls back after a failed commit as well (gorm v1.31.2 finisher_api.go, the deferred
	// Rollback on err != nil); on a real *sql.Tx that second call only returns sql.ErrTxDone
	wantLines(t, p.log, "BEGIN", "tx: INSERT a", "COMMIT", "ROLLBACK", "pool: INSERT after")
}

func TestInTx_PanicsLikeCWhenTheInstanceIsMissing(t *testing.T) {
	fakeDefault(t)
	r := mustPanic(t, func() {
		_ = InTx(context.Background(), func(context.Context) error { return nil }, "nope")
	})
	if !strings.Contains(fmt.Sprint(r), "nope") {
		t.Fatalf("recovered %v, want C's panic naming the instance", r)
	}
}
