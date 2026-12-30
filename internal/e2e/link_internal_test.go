package e2e

import (
	"bufio"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

// echoServer answers each line it reads with the same line.
func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer conn.Close(); _, _ = io.Copy(conn, conn) }()
		}
	}()
	return ln.Addr().String()
}

// roundTrip sends one line through conn and reads the echo, within d.
func roundTrip(conn net.Conn, line string, d time.Duration) (string, error) {
	_ = conn.SetDeadline(time.Now().Add(d))
	if _, err := conn.Write([]byte(line + "\n")); err != nil {
		return "", err
	}
	got, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return "", err
	}
	return got[:len(got)-1], nil
}

func dial(t *testing.T, l *Link) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", l.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// A link forwards; a cut closes open connections and every new one; a
// restore lets new ones through again.
func TestLinkCutAndRestore(t *testing.T) {
	l := newLink(t, "test", echoServer(t))
	t.Cleanup(l.close)
	open := dial(t, l)
	if got, err := roundTrip(open, "one", 5*time.Second); err != nil || got != "one" {
		t.Fatalf("through the open link: %q, %v", got, err)
	}

	l.Cut()
	if _, err := roundTrip(open, "two", 5*time.Second); err == nil {
		t.Error("a connection open before the cut still works")
	}
	if _, err := roundTrip(dial(t, l), "three", 5*time.Second); err == nil {
		t.Error("a connection made while cut works")
	}

	l.Restore()
	if got, err := roundTrip(dial(t, l), "four", 5*time.Second); err != nil || got != "four" {
		t.Errorf("after the restore: %q, %v", got, err)
	}
}

// A stall keeps connections open but forwards nothing, so the caller
// waits for its own deadline; a restore delivers what was held back.
func TestLinkStallAndRestore(t *testing.T) {
	l := newLink(t, "test", echoServer(t))
	t.Cleanup(l.close)
	conn := dial(t, l)
	if _, err := roundTrip(conn, "warm", 5*time.Second); err != nil {
		t.Fatal(err)
	}

	l.Stall()
	_ = conn.SetDeadline(time.Now().Add(300 * time.Millisecond))
	if _, err := conn.Write([]byte("held\n")); err != nil {
		t.Fatalf("write while stalled: %v; want it accepted", err)
	}
	reader := bufio.NewReader(conn)
	if _, err := reader.ReadString('\n'); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read while stalled: %v; want the caller's own deadline", err)
	}

	l.Restore()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if got, err := reader.ReadString('\n'); err != nil || got != "held\n" {
		t.Errorf("after the restore: %q, %v; want the held line", got, err)
	}
}

// With the replies stalled, the target gets the request (it does the
// work) but the caller hears nothing until its own deadline; the restore
// delivers the held answer.
func TestLinkStallRepliesAndRestore(t *testing.T) {
	received := make(chan string, 1)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil {
			return
		}
		received <- line
		_, _ = conn.Write([]byte("done " + line))
	}()
	l := newLink(t, "test", ln.Addr().String())
	t.Cleanup(l.close)

	l.StallReplies()
	conn := dial(t, l)
	_ = conn.SetDeadline(time.Now().Add(300 * time.Millisecond))
	if _, err := conn.Write([]byte("work\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	select {
	case got := <-received:
		if got != "work\n" {
			t.Fatalf("the target got %q, want the request", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the request didn't reach the target")
	}
	reader := bufio.NewReader(conn)
	if _, err := reader.ReadString('\n'); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read with the replies stalled: %v; want the caller's own deadline", err)
	}

	l.Restore()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if got, err := reader.ReadString('\n'); err != nil || got != "done work\n" {
		t.Errorf("after the restore: %q, %v; want the held answer", got, err)
	}
}

// A cut during a stall closes the stalled connections too.
func TestLinkCutEndsAStall(t *testing.T) {
	l := newLink(t, "test", echoServer(t))
	t.Cleanup(l.close)
	conn := dial(t, l)
	if _, err := roundTrip(conn, "warm", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	l.Stall()
	l.Cut()
	if _, err := roundTrip(conn, "x", 5*time.Second); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("a stalled connection after a cut: %v; want it closed, not waiting", err)
	}
}

// answeringTarget starts a server that reads one line per connection,
// sends it on the returned channel, and answers "done " + the line.
func answeringTarget(t *testing.T) (addr string, received <-chan string) {
	t.Helper()
	got := make(chan string, 4)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				line, err := bufio.NewReader(conn).ReadString('\n')
				if err != nil {
					return
				}
				got <- line
				_, _ = conn.Write([]byte("done " + line))
			}()
		}
	}()
	return ln.Addr().String(), got
}

// A cut during a stall loses what the stall held, as a dead network
// would: the held request never reaches the target.
func TestLinkCutDropsHeldData(t *testing.T) {
	addr, received := answeringTarget(t)
	l := newLink(t, "test", addr)
	t.Cleanup(l.close)
	conn := dial(t, l)
	l.Stall()
	if _, err := conn.Write([]byte("work\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	time.Sleep(100 * time.Millisecond) // the proxy has read the request and holds it
	l.Cut()
	select {
	case got := <-received:
		t.Errorf("the target got %q after the cut; want the held request lost", got)
	case <-time.After(500 * time.Millisecond):
	}
}

// Stall after StallReplies holds both ways and keeps the answers already
// held: none reaches the caller until the restore.
func TestLinkStallKeepsHeldReplies(t *testing.T) {
	addr, received := answeringTarget(t)
	l := newLink(t, "test", addr)
	t.Cleanup(l.close)
	conn := dial(t, l)
	l.StallReplies()
	if _, err := conn.Write([]byte("work\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("the request didn't reach the target")
	}
	time.Sleep(100 * time.Millisecond) // the proxy holds the answer
	l.Stall()
	reader := bufio.NewReader(conn)
	_ = conn.SetDeadline(time.Now().Add(300 * time.Millisecond))
	if got, err := reader.ReadString('\n'); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read after Stall: %q, %v; want the answer still held", got, err)
	}
	l.Restore()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if got, err := reader.ReadString('\n'); err != nil || got != "done work\n" {
		t.Errorf("after the restore: %q, %v; want the held answer", got, err)
	}
}

func TestViaLink(t *testing.T) {
	l := newLink(t, "test", echoServer(t))
	t.Cleanup(l.close)
	got, err := viaLink("postgres://u:p@localhost:5433/db?sslmode=disable", l)
	if want := "postgres://u:p@" + l.Addr() + "/db?sslmode=disable"; err != nil || got != want {
		t.Errorf("viaLink = %q, %v; want %q", got, err, want)
	}
	if hp, err := hostPort("redis://localhost:6379/3"); err != nil || hp != "localhost:6379" {
		t.Errorf("hostPort = %q, %v", hp, err)
	}
	if _, err := hostPort("redis://localhost/3"); err == nil {
		t.Error("hostPort accepted a URL without a port")
	}
}

// A shared socket kept by StopProgram outlives its view: the closed view
// stops accepting, a connection arriving with no view attached is closed
// at once, and a new view accepts on the same address. Without keep, a
// view's close closes the socket, as a server's own would.
func TestSharedListenerAcrossRestarts(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	s := newSharedListener(ln)

	serveOne := func(view net.Listener) <-chan error {
		done := make(chan error, 1)
		go func() {
			conn, err := view.Accept()
			if err != nil {
				done <- err
				return
			}
			_, err = conn.Write([]byte("hi\n"))
			conn.Close()
			done <- err
		}()
		return done
	}
	read := func() (string, error) {
		conn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			return "", err
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		return bufio.NewReader(conn).ReadString('\n')
	}

	first := s.view()
	if first.Addr().String() != ln.Addr().String() {
		t.Errorf("the view's address %s, want the socket's %s", first.Addr(), ln.Addr())
	}
	done := serveOne(first)
	if got, err := read(); err != nil || got != "hi\n" {
		t.Fatalf("first view: %q, %v", got, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	s.keep() // what StopProgram does before stopping the run
	_ = first.Close()
	if _, err := first.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Accept on a closed view: %v; want net.ErrClosed", err)
	}
	if got, err := read(); err == nil {
		t.Errorf("no view attached: read %q; want the connection closed", got)
	}

	second := s.view()
	done = serveOne(second)
	if got, err := read(); err != nil || got != "hi\n" {
		t.Errorf("second view: %q, %v", got, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// A stop that isn't StopProgram's: the port refuses afterwards.
	_ = second.Close()
	if conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
		conn.Close()
		t.Error("the socket still accepts after a view closed without keep")
	}
	var none *sharedListener
	if none.view() != nil {
		t.Error("a nil shared listener's view isn't a nil interface")
	}
}
