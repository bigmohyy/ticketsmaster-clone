package e2e

import (
	"errors"
	"net"
	"net/url"
	"sync"
	"testing"
)

// The links a test started WithLinks can break (group 7, F1 A): a TCP
// proxy on each connection between a program and what it depends on. A
// test cuts or stalls a link and restores it; the programs see real
// network failures, with nothing changed in their code.
const (
	// LinkPostgres carries the API's and the worker's database
	// connections. fakepay keeps its own (FAKEPAY_DATABASE_URL, direct):
	// it plays another company, whose database doesn't fail with ours. The
	// test's own checks (env.DB, Count) are direct too.
	LinkPostgres = "postgres"
	// LinkCacheRedis carries the API's and the worker's cache Redis.
	LinkCacheRedis = "cache_redis"
	// LinkLimitsRedis carries the API's rate limit Redis.
	LinkLimitsRedis = "limits_redis"
	// LinkProvider carries the API's and the worker's calls to fakepay
	// (PAYMENT_PROVIDER_URL). The fan's checkout page and the test's
	// Fakepay helpers reach fakepay directly.
	LinkProvider = "provider"
	// LinkWebhook carries fakepay's webhook deliveries to the API
	// (FAKEPAY_WEBHOOK_URL). The fans' requests reach the API directly.
	LinkWebhook = "webhook"
)

// linkState is what a link does with its connections.
type linkState int

const (
	linkOpen           linkState = iota // forwards both ways
	linkCut                             // closes every connection, new ones at once
	linkStalled                         // keeps connections open, forwards nothing
	linkRepliesStalled                  // forwards requests, holds the answers
)

// Link is one proxied connection a test can break. Safe for concurrent
// use.
type Link struct {
	name   string
	target string // ip:port it forwards to
	ln     net.Listener

	mu    sync.Mutex
	state linkState
	conns map[net.Conn]struct{} // both sides of every open connection
	// resume and resumeReplies are closed when a stall ends (new ones per
	// stall): the copies wait on them before writing, toward the target
	// (requests) and back (answers). StallReplies holds only the answers.
	resume, resumeReplies chan struct{}
}

// newLink starts a proxy on a free loopback port forwarding to target
// (host:port). It stops when the test ends.
func newLink(t *testing.T, name, target string) *Link {
	t.Helper()
	// Resolved once here: under load, Windows' resolver has timed out
	// looking up "localhost" (the flaky tests' round), and a link must
	// fail only when the test breaks it.
	addr, err := net.ResolveTCPAddr("tcp", target)
	if err != nil {
		t.Fatalf("link %s: %v", name, err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("link %s: %v", name, err)
	}
	l := &Link{name: name, target: addr.String(), ln: ln, conns: map[net.Conn]struct{}{}, resume: closedChan(), resumeReplies: closedChan()}
	go l.accept()
	return l
}

// closedChan returns a closed channel: no stall in progress.
func closedChan() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

// Addr is the proxy's host:port, which the programs connect to.
func (l *Link) Addr() string { return l.ln.Addr().String() }

// Cut breaks the link the way a dead network or a stopped server does:
// every open connection is closed now, and every new one is closed as
// soon as it is accepted, until Restore. Data a stall was holding is
// lost, as on a dead network: the connections are closed before the
// stall ends, so the held chunks have nowhere to go.
func (l *Link) Cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.state = linkCut
	for c := range l.conns {
		_ = c.Close()
	}
	clear(l.conns)
	l.endStall() // after the close: the waiting copies' writes fail
}

// Stall makes the link a black hole, as a hung server or a dropped
// packet path does: connections stay open and new ones are accepted, but
// nothing is forwarded either way, so callers wait until their own
// timeouts. Restore delivers what was held back.
func (l *Link) Stall() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state == linkStalled {
		return
	}
	if l.state == linkRepliesStalled {
		// Hold both ways now, still holding the answers already held.
		l.resume = make(chan struct{})
	} else {
		l.resume, l.resumeReplies = make(chan struct{}), make(chan struct{})
	}
	l.state = linkStalled
}

// StallReplies holds only the answers: requests reach the target, which
// does the work and answers, but the caller never hears back and waits
// until its own timeout, as when an answer is lost on the way back.
// Restore delivers the held answers (to whoever is still waiting).
func (l *Link) StallReplies() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state == linkRepliesStalled {
		return
	}
	l.endStall() // from Stall: let the held requests go
	l.state = linkRepliesStalled
	l.resume, l.resumeReplies = closedChan(), make(chan struct{})
}

// Restore makes the link work again. After a cut, new connections go
// through (the closed ones stay closed: the programs reconnect). After a
// stall (Stall or StallReplies), the held data flows on, to whoever is
// still waiting for it.
func (l *Link) Restore() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.endStall()
	l.state = linkOpen
}

// endStall ends a stall in progress (Stall or StallReplies). Called with
// l.mu held.
func (l *Link) endStall() {
	for _, c := range []chan struct{}{l.resume, l.resumeReplies} {
		select {
		case <-c:
		default:
			close(c)
		}
	}
}

// close stops the proxy and every connection (the test's cleanup).
func (l *Link) close() {
	_ = l.ln.Close()
	l.Cut()
}

func (l *Link) accept() {
	for {
		client, err := l.ln.Accept()
		if err != nil {
			return // closed by the cleanup
		}
		go l.serve(client)
	}
}

// serve forwards one connection, unless the link is cut.
func (l *Link) serve(client net.Conn) {
	l.mu.Lock()
	cut := l.state == linkCut
	l.mu.Unlock()
	if cut {
		_ = client.Close()
		return
	}
	server, err := net.Dial("tcp", l.target)
	if err != nil {
		_ = client.Close()
		return
	}
	// Registered under the lock, with the state checked again: a Cut
	// that ran during the dial must close this connection too.
	l.mu.Lock()
	if l.state == linkCut {
		l.mu.Unlock()
		_ = client.Close()
		_ = server.Close()
		return
	}
	l.conns[client], l.conns[server] = struct{}{}, struct{}{}
	l.mu.Unlock()

	done := make(chan struct{}, 2)
	go func() { l.copy(server, client, false); done <- struct{}{} }()
	go func() { l.copy(client, server, true); done <- struct{}{} }()
	<-done // one side ended: end both
	_ = client.Close()
	_ = server.Close()
	<-done
	l.mu.Lock()
	delete(l.conns, client)
	delete(l.conns, server)
	l.mu.Unlock()
}

// copy forwards src to dst, holding each chunk while the link is stalled
// that way (replies: from the target back to the caller).
func (l *Link) copy(dst, src net.Conn, replies bool) {
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			l.mu.Lock()
			resume := l.resume
			if replies {
				resume = l.resumeReplies
			}
			l.mu.Unlock()
			<-resume // closed unless a stall is in progress
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return // EOF or a closed connection: serve ends both sides
		}
	}
}

// viaLink returns rawURL with its host:port replaced by the link's
// (postgres://, redis:// or http:// URLs alike).
func viaLink(rawURL string, l *Link) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	u.Host = l.Addr()
	return u.String(), nil
}

// hostPort returns rawURL's host:port.
func hostPort(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	if u.Port() == "" {
		return "", errors.New("no port in " + u.Redacted())
	}
	return u.Host, nil
}
