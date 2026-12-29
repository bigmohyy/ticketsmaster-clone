package e2e

import (
	"net"
	"sync"
	"sync/atomic"
)

// sharedListener keeps one socket open across a program's restarts (F2
// A): a server closes its listener when it shuts down, so the harness
// owns the real one and gives each run of the program a view of it
// (attach). A run's server closing its view closes the real socket too,
// as without the harness (the shutdown tests check the port refuses),
// unless the stop is StopProgram's (keepOpen): then, while no run is
// attached, a connection is closed as soon as it arrives, as a stopped
// server's port refuses it, and StartProgram attaches the next run.
type sharedListener struct {
	real net.Listener
	// keepOpen is set by StopProgram before it stops the run, and cleared
	// by the next attach.
	keepOpen atomic.Bool

	mu  sync.Mutex
	cur *attachedListener // nil while the program is stopped
}

// newSharedListener starts handing ln's connections to the attached run.
func newSharedListener(ln net.Listener) *sharedListener {
	s := &sharedListener{real: ln}
	go s.pump()
	return s
}

// pump accepts every connection and gives it to the attached run.
func (s *sharedListener) pump() {
	for {
		conn, err := s.real.Accept()
		if err != nil {
			return // the real socket was closed (the test's cleanup)
		}
		s.mu.Lock()
		cur := s.cur
		s.mu.Unlock()
		if cur == nil {
			_ = conn.Close()
			continue
		}
		select {
		case cur.conns <- conn:
		case <-cur.done: // detached meanwhile
			_ = conn.Close()
		}
	}
}

// attach returns a listener for one run of the program: it accepts the
// socket's connections until that run closes it.
func (s *sharedListener) attach() net.Listener {
	a := &attachedListener{parent: s, conns: make(chan net.Conn), done: make(chan struct{})}
	s.keepOpen.Store(false)
	s.mu.Lock()
	s.cur = a
	s.mu.Unlock()
	return a
}

// attachedListener is the view of a sharedListener one run of a program
// serves on.
type attachedListener struct {
	parent *sharedListener
	conns  chan net.Conn
	done   chan struct{}
	once   sync.Once
}

// Accept implements net.Listener.
func (a *attachedListener) Accept() (net.Conn, error) {
	select {
	case conn := <-a.conns:
		return conn, nil
	case <-a.done:
		return nil, net.ErrClosed
	}
}

// Close implements net.Listener: it detaches this run, and closes the
// real socket unless StopProgram keeps it for the next run.
func (a *attachedListener) Close() error {
	var err error
	a.once.Do(func() {
		a.parent.mu.Lock()
		if a.parent.cur == a {
			a.parent.cur = nil
		}
		a.parent.mu.Unlock()
		close(a.done)
		if !a.parent.keepOpen.Load() {
			err = a.parent.real.Close()
		}
	})
	return err
}

// keep makes the next close of the attached view leave the real socket
// open (StopProgram). Safe on nil (no socket).
func (s *sharedListener) keep() {
	if s != nil {
		s.keepOpen.Store(true)
	}
}

// Addr implements net.Listener.
func (a *attachedListener) Addr() net.Addr { return a.parent.real.Addr() }
