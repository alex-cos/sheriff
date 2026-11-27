package nodes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alex-cos/sheriff/config"
)

// killTimeout bounds the wait for a process to exit once it has been killed.
const killTimeout = 5 * time.Second

// ServiceNode represents a single service within a dependency graph. Each node
// holds a command to run, configuration for retries and restart policies,
// and references to its dependencies (Children). A dependency shared by several
// services appears in the Children of each of them; Parent is the last one
// which declared it.
type ServiceNode struct {
	Name        string
	Command     string
	Argument    []string
	MaxRetries  int
	Parent      *ServiceNode
	Children    []*ServiceNode
	RestartDeps bool
	// StopTimeout is the time given to the dependencies to stop gracefully when
	// they are restarted along with this service.
	StopTimeout time.Duration
	cmd         *exec.Cmd
	done        chan struct{} // closed once the process of cmd has exited
	logger      *slog.Logger
	mu          sync.Mutex // protects the node state
	opMu        sync.Mutex // serializes Start, Stop and RestartStopped
}

// NewNode creates a standalone ServiceNode with the given name, command, and
// arguments. maxRetries sets the number of start attempts.
func NewNode(name, command string, arguments []string, maxRetries int) *ServiceNode {
	node := &ServiceNode{
		Name:        name,
		Command:     command,
		Argument:    arguments,
		MaxRetries:  3,
		Parent:      nil,
		Children:    []*ServiceNode{},
		RestartDeps: false,
	}
	if maxRetries > 0 {
		node.MaxRetries = maxRetries
	}

	return node
}

// NewServiceNodes builds a service graph from a Config. The root node is a
// virtual parent for all top-level services. It detects cyclic dependencies.
func NewServiceNodes(logger *slog.Logger, config *config.Config) (*ServiceNode, error) {
	root := NewNode("**root**", "", []string{}, 0)
	root.logger = logger.With(slog.String("name", "**root**"))

	for _, service := range config.Services {
		node := root.Find(service.Name)
		if node == nil {
			node = &ServiceNode{
				Name:   service.Name,
				logger: logger.With(slog.String("name", service.Name)),
			}
		}
		node.Command = service.Command
		node.Argument = service.Argument
		node.MaxRetries = service.MaxRetries
		node.RestartDeps = service.RestartDeps
		node.StopTimeout = config.GracePeriod()
		if node.MaxRetries <= 0 {
			node.MaxRetries = 3
		}

		for _, dep := range service.DependsOn {
			child := root.Find(dep)
			if child == nil {
				child = NewNode(dep, "", []string{}, 0)
				child.logger = logger.With(slog.String("name", dep))
			}
			if child.Find(node.Name) != nil {
				return root,
					fmt.Errorf("detected cyclic dependency between '%s' and '%s' services", node.Name, child.Name)
			}
			if node.hasAncestor(child.Name) {
				return root,
					fmt.Errorf("detected cyclic dependency between '%s' and '%s' services", node.Name, child.Name)
			}
			if child.Parent != nil {
				child.logger.Debug("dependency is shared",
					slog.String("dependent", node.Name),
				)
			}
			node.Add(child)
		}

		if node.Parent == nil {
			root.Add(node)
		}
	}

	return root, nil
}

func (node *ServiceNode) String() string {
	node.mu.Lock()
	defer node.mu.Unlock()

	return node.string(0)
}

func (node *ServiceNode) GetPID() *int32 {
	node.mu.Lock()
	defer node.mu.Unlock()

	return node.getPID()
}

// Add appends a child node and sets its parent reference.
func (node *ServiceNode) Add(child *ServiceNode) {
	if child == nil {
		return
	}

	node.mu.Lock()
	child.mu.Lock()

	child.Parent = node
	node.Children = append(node.Children, child)

	child.mu.Unlock()
	node.mu.Unlock()
}

// Find searches recursively for a child service by name.
// Returns nil if not found.
func (node *ServiceNode) Find(name string) *ServiceNode {
	node.mu.Lock()
	if node.Name == name {
		node.mu.Unlock()
		return node
	}
	children := make([]*ServiceNode, len(node.Children))
	copy(children, node.Children)
	node.mu.Unlock()

	for _, child := range children {
		found := child.Find(name)
		if found != nil {
			return found
		}
	}

	return nil
}

// Start launches the service and all its dependencies, each one once.
// Dependencies are started before the services which depend on them.
func (node *ServiceNode) Start(ctx context.Context) error {
	node.opMu.Lock()
	defer node.opMu.Unlock()

	for _, n := range node.ordered() {
		err := n.startSelf(ctx)
		if err != nil {
			return err
		}
	}

	return nil
}

// Stop terminates the service and all its dependencies, in reverse starting
// order: a service is stopped before the ones it depends on. It attempts a
// graceful terminate first and falls back to Kill if the context expires. Once
// it has expired, the remaining services are killed immediately.
func (node *ServiceNode) Stop(ctx context.Context) {
	node.opMu.Lock()
	defer node.opMu.Unlock()

	for _, n := range slices.Backward(node.ordered()) {
		n.stopSelf(ctx)
	}
}

// RestartStopped checks the service and all its dependencies. Any service whose
// process has exited is restarted. When RestartDeps is enabled, its
// dependencies are stopped and re-started too, to ensure dependency
// consistency.
func (node *ServiceNode) RestartStopped(ctx context.Context) {
	node.opMu.Lock()
	defer node.opMu.Unlock()

	for _, n := range node.ordered() {
		n.restartIfStopped(ctx)
	}
}

// Status returns the total number of dependencies, direct or not, and how many
// are running. Shared dependencies are counted once.
func (node *ServiceNode) Status() (int, int) {
	list := node.ordered()
	dependencies := list[:len(list)-1]

	running := 0
	for _, dep := range dependencies {
		if dep.IsRunning() {
			running++
		}
	}

	return len(dependencies), running
}

// IsRunning reports whether the underlying OS process is still alive.
func (node *ServiceNode) IsRunning() bool {
	node.mu.Lock()
	defer node.mu.Unlock()

	return node.isRunning()
}

// Non Exported methods

// ordered returns the node and all its dependencies, each exactly once, every
// dependency being listed before its dependents. The node itself comes last.
func (node *ServiceNode) ordered() []*ServiceNode {
	var (
		list  []*ServiceNode
		visit func(*ServiceNode)
	)
	seen := map[*ServiceNode]bool{}
	visit = func(n *ServiceNode) {
		if seen[n] {
			return
		}
		seen[n] = true

		n.mu.Lock()
		children := slices.Clone(n.Children)
		n.mu.Unlock()

		for _, child := range children {
			visit(child)
		}
		list = append(list, n)
	}
	visit(node)

	return list
}

// startSelf starts the process of this node only.
func (node *ServiceNode) startSelf(ctx context.Context) error {
	node.mu.Lock()
	defer node.mu.Unlock()

	if node.Command == "" {
		return nil
	}

	return node.start(ctx)
}

// stopSelf stops the process of this node only.
func (node *ServiceNode) stopSelf(ctx context.Context) {
	node.mu.Lock()
	defer node.mu.Unlock()

	node.stop(ctx)
}

func (node *ServiceNode) restartIfStopped(ctx context.Context) {
	if node.Command == "" || node.IsRunning() {
		return
	}
	node.logger.Warn("service is not running, restarting")

	if node.RestartDeps {
		node.restartDependencies(ctx)
	}
	node.restart(ctx)
}

func (node *ServiceNode) restartDependencies(ctx context.Context) {
	list := node.ordered()
	dependencies := list[:len(list)-1]

	// The deadline applies to the stop only: the context given to restart also
	// bounds the lifetime of the new processes.
	stopCtx, cancel := context.WithTimeout(ctx, node.StopTimeout)
	defer cancel()

	for _, dep := range slices.Backward(dependencies) {
		dep.stopSelf(stopCtx)
	}
	for _, dep := range dependencies {
		dep.restart(ctx)
	}
}

func (node *ServiceNode) restart(ctx context.Context) {
	err := node.startSelf(ctx)
	if err != nil {
		node.logger.Error("failed to restart", slog.String("error", err.Error()))
	}
}

func (node *ServiceNode) getPID() *int32 {
	if node.cmd == nil {
		return nil
	}
	pid := int32(node.cmd.Process.Pid) // nolint: gosec

	return &pid
}

func (node *ServiceNode) isRunning() bool {
	if node.done == nil {
		return false
	}
	select {
	case <-node.done:
		return false
	default:
		return true
	}
}

func (node *ServiceNode) string(level int) string {
	var (
		indent strings.Builder
		str    strings.Builder
	)

	for range level {
		indent.WriteString("  ")
	}
	pid := node.getPID()
	fmt.Fprintf(&str, "%sName: %s\n", indent.String(), node.Name)
	fmt.Fprintf(&str, "%sCommand: %s\n", indent.String(), node.Command)
	fmt.Fprintf(&str, "%sArgument: %s\n", indent.String(), node.Argument)
	if pid != nil {
		fmt.Fprintf(&str, "%sPID: %d\n", indent.String(), *pid)
	}
	fmt.Fprintf(&str, "%sIsRunning: %v\n", indent.String(), node.isRunning())
	if len(node.Children) > 0 {
		str.WriteString(indent.String())
		str.WriteString("Children:\n")
		for _, child := range node.Children {
			child.mu.Lock()
			str.WriteString(child.string(level + 1))
			child.mu.Unlock()
		}
	}

	return str.String()
}

func (node *ServiceNode) hasAncestor(name string) bool {
	for p := node.Parent; p != nil; p = p.Parent {
		if p.Name == name {
			return true
		}
	}
	return false
}

func (node *ServiceNode) start(ctx context.Context) error {
	if node.isRunning() {
		return nil
	}

	path, err := exec.LookPath(node.Command)
	if err != nil {
		node.logger.Error("command not found", slog.String("command", node.Command))
		return fmt.Errorf("command not found: %s", node.Command)
	}

	var lastErr error
	for i := range node.MaxRetries {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		cmd := exec.CommandContext(ctx, path, node.Argument...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr

		err = cmd.Start()
		if err == nil {
			node.cmd = cmd
			node.done = make(chan struct{})
			node.logger.Info("service has started successfully")
			go node.wait(cmd, node.done)
			return nil
		}

		lastErr = err
		node.logger.Error("failed to start",
			slog.String("command", node.Command),
			slog.Int("attempt", i+1),
			slog.Int("maxRetries", node.MaxRetries),
			slog.String("error", err.Error()),
		)
	}

	return fmt.Errorf("failed to start %s after %d attempts: %w",
		node.Command, node.MaxRetries, lastErr)
}

// wait reaps the process as soon as it exits, whatever the reason, then closes
// done. Without it, an exited process would remain a zombie on Unix.
func (node *ServiceNode) wait(cmd *exec.Cmd, done chan<- struct{}) {
	defer close(done)

	err := cmd.Wait()
	if err != nil {
		node.logger.Info("service has exited", slog.String("status", err.Error()))
		return
	}
	node.logger.Info("service has exited")
}

func (node *ServiceNode) stop(ctx context.Context) {
	if !node.isRunning() {
		return
	}
	proc := node.cmd.Process

	if ctx.Err() == nil {
		err := proc.Signal(syscall.SIGTERM)
		if err == nil {
			select {
			case <-node.done:
				return
			case <-ctx.Done():
				node.logger.Warn("stop timed out, force killing")
			}
		} else {
			// SIGTERM cannot be sent on Windows.
			node.logger.Debug("failed to terminate, killing", slog.String("error", err.Error()))
		}
	}

	err := proc.Kill()
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		node.logger.Error("failed to kill", slog.String("error", err.Error()))
	}
	select {
	case <-node.done:
	case <-time.After(killTimeout):
		node.logger.Error("process is still running after kill")
	}
}
