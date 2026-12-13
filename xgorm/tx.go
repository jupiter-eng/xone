package xgorm

import (
	"context"
	"sync/atomic"

	"gorm.io/gorm"

	"github.com/jupiter-eng/xone/xerror"
)

// txKey is where InTx keeps its transaction in a ctx, one key per instance name: a transaction on
// default is never handed out by CWithCtx(ctx, "report"), and the two can be open at the same time.
type txKey struct{ name string }

// txState is the transaction a ctx carries.
//
// done is set once the transaction has ended (committed, rolled back or panicked). A ctx outlives
// the transaction it carried -- a goroutine started inside the callback, a context.WithoutCancel
// copy handed to background work -- and a finished *gorm.DB only answers "transaction has already
// been committed or rolled back". With done set, that ctx behaves as one that never carried a
// transaction: CWithCtx hands out the pool and InTx starts a new transaction. It is atomic because
// the goroutine reading it is not the one that set it.
type txState struct {
	tx   *gorm.DB
	done atomic.Bool
}

// activeTx returns the transaction ctx carries for the instance, if it is still open
func activeTx(ctx context.Context, name string) (*gorm.DB, bool) {
	s, ok := ctx.Value(txKey{name}).(*txState)
	if !ok || s.done.Load() {
		return nil, false
	}
	return s.tx, true
}

// instanceName is the registry name a variadic name argument stands for
func instanceName(name []string) string {
	if len(name) > 0 {
		return name[0]
	}
	return DefaultName
}

// InTx runs fn in a transaction on the named instance (default without a name): fn returning nil
// commits, returning an error or panicking rolls back.
//
// Inside fn, every xgorm.CWithCtx(ctx) for the same instance is that transaction, so the DAOs fn
// calls take part without passing a *gorm.DB around or changing how they are written. They have to
// be given fn's ctx, not one captured from outside -- which is why the parameter is called ctx:
// written as func(ctx context.Context) error, it shadows the outer ctx, and a DAO call inside
// cannot reach for the one without the transaction by mistake.
//
// When ctx already carries an open transaction on the instance, InTx joins it and runs fn directly:
// a service that opens a transaction can call another that opens one too, and both write in the
// outer transaction. It follows that a joined InTx returning nil does not mean anything has been
// committed yet -- whatever has to happen after the commit (publishing a message, say) belongs
// after the outermost InTx. An error from a joined InTx rolls back nothing on its own: it is
// returned to the caller, and the outer transaction rolls back only when the error makes it out of
// the outer fn.
//
// fn's own error is returned as it is, so errors.Is / errors.As work on it unchanged; only a failure
// to begin or commit is wrapped as an xgorm error. A transaction on another instance is a separate
// transaction: InTx does not make two databases commit together.
//
// The transaction is one connection, which is not safe for concurrent use: fn must not use the
// ctx it is given from several goroutines at once. Once InTx returns, that ctx no longer carries
// the transaction, so work it was handed to that runs later goes to the pool.
func InTx(ctx context.Context, fn func(ctx context.Context) error, name ...string) error {
	n := instanceName(name)
	if _, ok := activeTx(ctx, n); ok {
		return fn(ctx)
	}

	s := &txState{}
	defer s.done.Store(true) // on every way out, a panic included

	var fnErr error
	err := C(name...).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		s.tx = tx
		fnErr = fn(context.WithValue(ctx, txKey{n}, s))
		return fnErr
	})
	if fnErr != nil {
		return fnErr
	}
	if err != nil {
		return xerror.Newf("xgorm", "execute", "transaction on instance %s: %w", n, err)
	}
	return nil
}
