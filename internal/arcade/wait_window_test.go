package arcade

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
	"time"
)

// `docker wait` only returns when the container stops, so its bounded window
// lapsing on a live server is the normal case. It used to be logged as
// "docker wait failed" about once a minute per server (thousands of lines a
// day on a real panel) and re-armed only after a backoff that grew to 32s,
// during which an exit went unwatched.
func TestWaitWindowLapseOnARunningContainerIsQuietAndImmediate(t *testing.T) {
	mgr := NewManager(t.TempDir(), NewHub())
	if err := mgr.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	s := mgr.List()[0]
	s.mu.Lock()
	s.Runtime = RuntimeDocker
	s.Status = StatusRunning
	s.mu.Unlock()

	oldState, oldWait := containerState, dockerWait
	t.Cleanup(func() { containerState, dockerWait = oldState, oldWait })
	containerState = func(string) ContainerState { return ContainerRunning }

	const lapses = 5
	calls := 0
	dockerWait = func(ctx context.Context, name string) ([]byte, error) {
		calls++
		if calls <= lapses {
			return nil, context.DeadlineExceeded
		}
		return []byte("0\n"), nil // then the server stops cleanly
	}

	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	done := make(chan struct{})
	start := time.Now()
	go func() {
		(&dockerRunner{mgr: mgr}).watchExit(context.Background(), s, "gamepanel-"+s.ID)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("watchExit backed off between window lapses instead of re-arming at once")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("re-arming took %s; a lapse on a running container should not back off", elapsed)
	}
	if calls != lapses+1 {
		t.Fatalf("docker wait called %d times, want %d", calls, lapses+1)
	}
	if strings.Contains(buf.String(), "docker wait failed") {
		t.Fatalf("a normal window lapse was logged as a failure:\n%s", buf.String())
	}
	if got := s.State(); got != StatusStopped {
		t.Fatalf("the clean exit after the lapses was not reported: state %q", got)
	}
}

// A lapse on a container that is no longer running is not the quiet case: the
// existing path must still report it.
func TestWaitWindowLapseOnAGoneContainerStillReportsTheExit(t *testing.T) {
	mgr := NewManager(t.TempDir(), NewHub())
	if err := mgr.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	s := mgr.List()[0]
	s.mu.Lock()
	s.Runtime = RuntimeDocker
	s.Status = StatusRunning
	s.mu.Unlock()

	oldState, oldWait := containerState, dockerWait
	t.Cleanup(func() { containerState, dockerWait = oldState, oldWait })
	containerState = func(string) ContainerState { return ContainerMissing }
	dockerWait = func(ctx context.Context, name string) ([]byte, error) {
		return nil, context.DeadlineExceeded
	}

	done := make(chan struct{})
	go func() {
		(&dockerRunner{mgr: mgr}).watchExit(context.Background(), s, "gamepanel-"+s.ID)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("watchExit kept waiting on a container that is gone")
	}
	if got := s.State(); got == StatusRunning {
		t.Fatalf("a gone container is still shown as %q", got)
	}
}
