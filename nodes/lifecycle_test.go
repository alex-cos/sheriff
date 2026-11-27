package nodes_test

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/alex-cos/sheriff/config"
	"github.com/alex-cos/sheriff/nodes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	helperMarker  = "sheriff-helper"
	helperSleep   = "sleep"
	helperExit    = "exit"
	helperStubben = "ignore-sigterm"
)

// TestHelperProcess is not a real test: it is the process managed by the
// lifecycle tests, which re-execute the test binary to stay cross-platform.
func TestHelperProcess(t *testing.T) {
	t.Parallel()

	args := flag.Args()
	if len(args) != 2 || args[0] != helperMarker {
		return
	}
	switch args[1] {
	case helperStubben:
		signal.Ignore(syscall.SIGTERM)
		time.Sleep(time.Minute)
	case helperSleep:
		time.Sleep(time.Minute)
	}
	os.Exit(0)
}

func helperService(name, mode string, dependsOn ...string) config.ServiceConfig {
	return config.ServiceConfig{
		Name:      name,
		Command:   os.Args[0],
		Argument:  []string{"-test.run=^TestHelperProcess$", "--", helperMarker, mode},
		DependsOn: dependsOn,
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

// names returns, in logging order, the services which logged msg.
func (b *syncBuffer) names(t *testing.T, msg string) []string {
	t.Helper()

	b.mu.Lock()
	defer b.mu.Unlock()

	names := []string{}
	for line := range bytes.Lines(b.buf.Bytes()) {
		var entry struct {
			Msg  string `json:"msg"`
			Name string `json:"name"`
		}
		require.NoError(t, json.Unmarshal(line, &entry))
		if entry.Msg == msg {
			names = append(names, entry.Name)
		}
	}

	return names
}

func newTree(t *testing.T, services ...config.ServiceConfig) (*nodes.ServiceNode, *syncBuffer) {
	t.Helper()

	logs := &syncBuffer{}
	root, err := nodes.NewServiceNodes(
		slog.New(slog.NewJSONHandler(logs, nil)),
		&config.Config{Services: services},
	)
	require.NoError(t, err)
	// The test context is already canceled during cleanup: Stop kills at once.
	t.Cleanup(func() { root.Stop(t.Context()) })

	return root, logs
}

func waitExit(t *testing.T, node *nodes.ServiceNode) {
	t.Helper()

	require.Eventually(t, func() bool { return !node.IsRunning() },
		10*time.Second, 20*time.Millisecond, "%s should be reported as stopped", node.Name)
}

func TestServiceNode_RestartStopped_ExitedProcess(t *testing.T) {
	t.Parallel()

	root, logs := newTree(t, helperService("short", helperExit))
	require.NoError(t, root.Start(t.Context()))

	node := root.Find("short")
	waitExit(t, node)
	firstPID := *node.GetPID()

	root.RestartStopped(t.Context())

	assert.NotEqual(t, firstPID, *node.GetPID())
	assert.Equal(t, []string{"short", "short"}, logs.names(t, "service has started successfully"))
}

func TestServiceNode_SharedDependency(t *testing.T) {
	t.Parallel()

	root, logs := newTree(t,
		helperService("db", helperSleep),
		helperService("api", helperSleep, "db"),
		helperService("worker", helperSleep, "db"),
	)
	require.NoError(t, root.Start(t.Context()))

	total, running := root.Status()
	assert.Equal(t, 3, total)
	assert.Equal(t, 3, running)

	root.Stop(t.Context())

	assert.Equal(t, []string{"db", "api", "worker"}, logs.names(t, "service has started successfully"))
	assert.Equal(t, []string{"worker", "api", "db"}, logs.names(t, "service has exited"))
}

func TestServiceNode_RestartStopped_RestartDeps(t *testing.T) {
	t.Parallel()

	app := helperService("app", helperExit, "api", "db")
	app.RestartDeps = true
	root, logs := newTree(t,
		app,
		helperService("api", helperSleep, "db"),
		helperService("db", helperSleep),
	)
	require.NoError(t, root.Start(t.Context()))
	waitExit(t, root.Find("app"))

	root.RestartStopped(t.Context())
	waitExit(t, root.Find("app"))

	assert.Equal(t,
		[]string{"db", "api", "app", "db", "api", "app"},
		logs.names(t, "service has started successfully"))
	assert.Equal(t,
		[]string{"app", "api", "db", "app"},
		logs.names(t, "service has exited"))
}

func TestServiceNode_Stop_ExpiredContext(t *testing.T) {
	t.Parallel()

	root, _ := newTree(t,
		helperService("db", helperSleep),
		helperService("api", helperSleep, "db"),
	)
	require.NoError(t, root.Start(t.Context()))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	root.Stop(ctx)

	assert.False(t, root.Find("api").IsRunning(), "api should be stopped")
	assert.False(t, root.Find("db").IsRunning(), "db should be stopped")
}

func TestServiceNode_Stop_Timeout(t *testing.T) {
	t.Parallel()

	root, _ := newTree(t,
		helperService("db", helperSleep),
		helperService("api", helperStubben, "db"),
	)
	require.NoError(t, root.Start(t.Context()))
	// Leave the helper time to ignore SIGTERM (relevant on Unix only).
	time.Sleep(500 * time.Millisecond)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	t.Cleanup(cancel)
	root.Stop(ctx)

	assert.False(t, root.Find("api").IsRunning(), "api should be force-killed")
	assert.False(t, root.Find("db").IsRunning(), "db should be stopped after the timeout")
}

// A dependency ignoring SIGTERM must not block a restart. Only Unix can hang
// here, as processes are always killed at once on Windows.
func TestServiceNode_RestartStopped_StubbornDependency(t *testing.T) {
	t.Parallel()

	app := helperService("app", helperExit, "db")
	app.RestartDeps = true
	root, logs := newTree(t, app, helperService("db", helperStubben))
	root.Find("app").StopTimeout = time.Second
	require.NoError(t, root.Start(t.Context()))
	// Leave the helper time to ignore SIGTERM (relevant on Unix only).
	time.Sleep(500 * time.Millisecond)
	waitExit(t, root.Find("app"))

	restarted := make(chan struct{})
	go func() {
		defer close(restarted)
		root.RestartStopped(t.Context())
	}()
	select {
	case <-restarted:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "restart is blocked by the dependency")
	}

	assert.True(t, root.Find("db").IsRunning(), "the stop deadline must not kill the new process")
	assert.Equal(t,
		[]string{"db", "app", "db", "app"},
		logs.names(t, "service has started successfully"))
}
