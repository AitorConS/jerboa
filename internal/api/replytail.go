package api

import (
	"errors"
	"fmt"
	"net"
	"time"
)

// replyTailTimeout bounds how long the rest of a streamed call's reply may
// take once its first byte has arrived. The daemon writes a reply in one
// piece, so a reply that has begun and then stops is from a daemon that died
// while sending it. Its close would end the read, except that on Windows an
// AF_UNIX close does not always reach the peer's pending read, and the call
// would then wait forever. How long the daemon takes before it starts to
// answer (a build, a seed, an import) stays unbounded.
var replyTailTimeout = 15 * time.Second

// replyTail is the reader under a streamed call's JSON decoder. It passes
// reads through until arm is called; from then on, once a byte of the reply
// has arrived, every further read must return within replyTailTimeout.
type replyTail struct {
	conn    net.Conn
	armed   bool
	started bool
}

func (r *replyTail) Read(p []byte) (int, error) {
	if r.started {
		if err := r.conn.SetReadDeadline(time.Now().Add(replyTailTimeout)); err != nil {
			return 0, fmt.Errorf("bound the rest of the reply: %w", err)
		}
	}
	n, err := r.conn.Read(p)
	if r.armed && n > 0 {
		r.started = true
	}
	return n, err //nolint:wrapcheck // a reader returns its source's errors as they are
}

// arm marks the start of the wait for the reply.
func (r *replyTail) arm() { r.armed = true }

// explain names a reply that stopped part-way, so the caller is told the
// daemon went away instead of seeing a bare timeout.
func (r *replyTail) explain(err error) error {
	var ne net.Error
	if r.started && errors.As(err, &ne) && ne.Timeout() {
		return fmt.Errorf("the daemon stopped part-way through its reply and sent nothing more for %s; it may have exited (check `jerboa daemon status`): %w", replyTailTimeout, err)
	}
	return err
}
