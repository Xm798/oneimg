package shutdown

import (
	"context"
	"os"
	"regexp"
	"testing"
	"testing/synctest"
	"time"
)

func TestDetachedWorkEndsSoonAfterTheServerCancelsRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, stopServer := context.WithCancel(context.Background())
		request, disconnect := context.WithCancel(BaseContext(server))
		detached, cancel := Detach(request, time.Minute)
		defer cancel()

		disconnect()
		time.Sleep(20 * time.Second)
		if err := detached.Err(); err != nil {
			t.Fatalf("detached work ended with the request: %v", err)
		}
		stopServer()
		time.Sleep(detachedLimit - time.Millisecond)
		if err := detached.Err(); err != nil {
			t.Fatalf("detached work got no time to finish: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
		if detached.Err() == nil {
			t.Fatal("detached work outlived the server")
		}

		late, cancelLate := Detach(request, time.Minute)
		defer cancelLate()
		started := time.Now()
		<-late.Done()
		if elapsed := time.Since(started); elapsed != detachedLimit {
			t.Fatalf("work detached during the shutdown ended after %v, want %v", elapsed, detachedLimit)
		}
	})
}

func TestDetachWithoutAServerKeepsItsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		request, disconnect := context.WithCancel(context.Background())
		disconnect()
		detached, cancel := Detach(request, time.Minute)
		defer cancel()
		started := time.Now()
		<-detached.Done()
		if elapsed := time.Since(started); elapsed != time.Minute {
			t.Fatalf("ended after %v, want 1m", elapsed)
		}
	})
}

func TestShutdownFitsTheContainerStopPeriod(t *testing.T) {
	const margin = 3 * time.Second
	for _, file := range []string{"docker-compose.yml.example", "docker-compose.postgres.yml.example"} {
		content, err := os.ReadFile("../../../" + file)
		if err != nil {
			t.Fatal(err)
		}
		match := regexp.MustCompile(`stop_grace_period: (\S+)`).FindSubmatch(content)
		if match == nil {
			t.Fatalf("%s sets no stop_grace_period", file)
		}
		period, err := time.ParseDuration(string(match[1]))
		if err != nil {
			t.Fatal(err)
		}
		if total := Grace + HardWait + margin; total > period {
			t.Fatalf("%s kills the container after %v, but a shutdown can take %v", file, period, total)
		}
	}
}
