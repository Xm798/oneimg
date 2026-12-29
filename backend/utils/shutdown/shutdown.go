// Package shutdown defines how long a stopping server waits for its requests.
//
// Grace and HardWait together must stay below the stop_grace_period of the
// Compose templates, after which the container is killed.
package shutdown

import (
	"context"
	"time"
)

const (
	// Grace is how long running requests may take to finish by themselves.
	Grace = 25 * time.Second
	// HardWait is how long cancelled requests may take to return before the
	// database closes. An upload can still go through five detached steps: storing
	// derived images, undoing a B2 write, committing, checking the commit and
	// removing its objects.
	HardWait = 5 * detachedLimit

	detachedLimit = 2400 * time.Millisecond
)

type serverKey struct{}

// BaseContext returns the context from which a server derives its requests, so
// that Detach notices when the server cancels them.
func BaseContext(server context.Context) context.Context {
	return context.WithValue(server, serverKey{}, server)
}

// Detach returns a context for work that has to follow a storage change that
// already happened. It outlives the request and ends after timeout, or after a
// shorter limit once the server has cancelled its requests.
func Detach(request context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	detached, cancel := context.WithTimeout(context.WithoutCancel(request), timeout)
	server, ok := request.Value(serverKey{}).(context.Context)
	if !ok {
		return detached, cancel
	}
	stop := context.AfterFunc(server, func() { time.AfterFunc(detachedLimit, cancel) })
	return detached, func() {
		stop()
		cancel()
	}
}
