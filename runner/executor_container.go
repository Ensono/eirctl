package runner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/Ensono/eirctl/internal/securehttp"
	"github.com/Ensono/eirctl/internal/utils"
	"github.com/Ensono/eirctl/variables"
	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/k0kubun/go-ansi"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/schollz/progressbar/v3"
	"github.com/sirupsen/logrus"
	"mvdan.cc/sh/v3/interp"
)

var (
	ErrImagePull                        = errors.New("failed to pull container image")
	ErrRegistryAuth                     = errors.New("failed to auth to registry")
	ErrContainerCreate                  = errors.New("failed to create container")
	ErrContainerAttach                  = errors.New("failed to attach container")
	ErrContainerStart                   = errors.New("failed to start container")
	ErrContainerWait                    = errors.New("failed to wait for container")
	ErrContainerLogs                    = errors.New("failed to get container logs")
	ErrContainerExecCmd                 = errors.New("failed to run cmd in container")
	ErrContainerMultiplexedStdoutStream = errors.New("failed to de-muiltiplex the stream")
)

// ContainerExecutorIface interface used by this implementation
type ContainerExecutorIface interface {
	Close() error
	ImagePull(ctx context.Context, refStr string, options image.PullOptions) (io.ReadCloser, error)
	ContainerCreate(ctx context.Context, config *container.Config, hostConfig *container.HostConfig, networkingConfig *network.NetworkingConfig, platform *ocispec.Platform, containerName string) (container.CreateResponse, error)
	ContainerStart(ctx context.Context, containerID string, options container.StartOptions) error
	ContainerStop(ctx context.Context, containerID string, options container.StopOptions) error
	ContainerRemove(ctx context.Context, containerID string, options container.RemoveOptions) error
	ContainerWait(ctx context.Context, containerID string, condition container.WaitCondition) (<-chan container.WaitResponse, <-chan error)
	ContainerLogs(ctx context.Context, containerID string, options container.LogsOptions) (io.ReadCloser, error)
	ContainerInspect(ctx context.Context, containerID string) (container.InspectResponse, error)
	// Shell
	ContainerAttach(ctx context.Context, container string, options container.AttachOptions) (types.HijackedResponse, error)
	ContainerResize(ctx context.Context, containerID string, options container.ResizeOptions) error
}

type ContainerExecutor struct {
	// containerClient encapsulates the underlying container client used to interact with the container runtime.
	cc ContainerExecutorIface
	// execContext holds the execution context for the container executor.
	// this is supplied by the user via the config for that specific context
	//  - includes container specific props as well as generic context props such up/down/before/after
	execContext *ExecutionContext
	termUtils   *TerminalUtils
}

type ContainerOpts func(*ContainerExecutor)

// NewContainerExecutor initialises an OCI compliant client
//
// Docker endpoint and credentials are configured through the environment.
func NewContainerExecutor(execContext *ExecutionContext, opts ...ContainerOpts) (*ContainerExecutor, error) {
	c, err := client.NewClientWithOpts(client.WithHostFromEnv(), client.WithVersionFromEnv(),
		client.WithAPIVersionNegotiation(), withDockerTransportPolicy)
	if err != nil {
		return nil, err
	}

	tu := NewTerminalUtils(&realTerminal{})

	ce := &ContainerExecutor{
		cc:          c,
		execContext: execContext,
		termUtils:   tu,
	}

	for _, opt := range opts {
		opt(ce)
	}

	return ce, nil
}

func withDockerTransportPolicy(c *client.Client) error {
	endpoint, err := client.ParseHostURL(c.DaemonHost())
	if err != nil {
		return err
	}
	switch endpoint.Scheme {
	case "unix", "npipe":
		return nil
	case "tcp":
	default:
		return fmt.Errorf("unsupported Docker endpoint protocol %q; use a local socket or tcp with TLS", endpoint.Scheme)
	}

	if certPath := os.Getenv(client.EnvOverrideCertPath); certPath != "" {
		if err := client.WithTLSClientConfig(filepath.Join(certPath, "ca.pem"),
			filepath.Join(certPath, "cert.pem"), filepath.Join(certPath, "key.pem"))(c); err != nil {
			return fmt.Errorf("configure Docker TLS credentials: %w", err)
		}
	}

	httpClient := c.HTTPClient()
	transport, ok := httpClient.Transport.(*http.Transport)
	if !ok {
		return errors.New("unable to configure Docker TLS: unexpected HTTP transport")
	}
	configuredTLS := transport.TLSClientConfig
	transport.TLSClientConfig = securehttp.ClientTLS(nil)
	if configuredTLS != nil {
		if err := securehttp.ValidateClientCertificates(configuredTLS.Certificates); err != nil {
			return fmt.Errorf("validate Docker TLS credentials: %w", err)
		}
		transport.TLSClientConfig.RootCAs = configuredTLS.RootCAs
		transport.TLSClientConfig.Certificates = configuredTLS.Certificates
	}
	return nil
}

func WithContainerClient(client ContainerExecutorIface) ContainerOpts {
	return func(ce *ContainerExecutor) {
		ce.cc = client
	}
}

func (e *ContainerExecutor) WithReset(doReset bool) {
	// Container executors are created per execution and have no resettable state.
}

func (e *ContainerExecutor) WithTerminalUtils(tu *TerminalUtils) {
	e.termUtils = tu
}

// Execute executes given job with provided context
// Returns job output
func (e *ContainerExecutor) Execute(ctx context.Context, job *Job) ([]byte, error) {
	defer e.cc.Close()

	containerContext := e.execContext.Container()

	// template the container name - this can be useful when you need to re-use the same image with separate SHAs
	// or if you build an image for downstream use in the same pipeline.
	//
	// NOTE: During the graph building phase the template value is stored against the context node
	// it is always resolved/templated at runtime and throws an error if not provided or a default mechanism is missing
	templatedImageName, err := utils.ParseTemplate(containerContext.Image, job.Vars.Map(), job.Env.Map())
	if err != nil {
		logrus.Debug(err)
	}
	containerContext.Image = templatedImageName

	cmd := containerContext.ShellArgs
	cmd = append(cmd, job.Command)
	tty, attachStdin := false, false
	remoteDir := ""
	if e.execContext.Dir != job.Dir {
		remoteDir = job.Dir
	}
	// everything in the container is relative to the `/eirctl` directory
	// we want to use a path.Join to avoid any issues with different OS path separators
	// this is the target in the container which currently only supports Linux paths
	wd := path.Join("/eirctl", remoteDir)
	// adding the opiniated PWD into the Container Env as per the wd variable
	cEnv := utils.ConvertEnv(utils.ConvertToMapOfStrings(
		job.Env.Merge(variables.FromMap(map[string]string{"PWD": wd})).
			Merge(variables.FromMap(containerContext.envOverride)).
			Map()))

	containerConfig, hostConfig := platformContainerConfig(containerContext, cEnv, cmd, wd, tty, attachStdin)

	if job.IsShell && job.Stdin != nil {
		return e.shell(ctx, containerConfig, hostConfig, job)
	}
	return e.execute(ctx, containerConfig, hostConfig, job)
}

// Container pull images - all contexts that have a container property
func (e *ContainerExecutor) PullImage(ctx context.Context, containerConf *container.Config) error {
	pullOpts, err := platformPullOptions(ctx, containerConf)
	if err != nil {
		logrus.Debugf("platformPullOptions err: %v", err)
		return err
	}

	// if timeout has been set on the context
	// we create a new context with timeout value
	if e.execContext.container.pullTimeout > 0 {
		var cancel func()
		ctx, cancel = context.WithTimeout(ctx, time.Duration(e.execContext.container.pullTimeout)*time.Second)
		defer cancel()
	}

	reader, err := e.cc.ImagePull(ctx, containerConf.Image, pullOpts)
	if err != nil {
		logrus.Tracef("e.cc.ImagePull err: %v\n opts: %+v", err, pullOpts)
		return fmt.Errorf("%v\n%w", err, ErrImagePull)
	}

	defer reader.Close()
	// in non TTY environment we want to update the bar every 3 seconds
	throttle := time.Duration(0)
	if len(os.Getenv("CI")) > 0 {
		throttle = 3 * time.Second
	}

	// container.ImagePull is asynchronous.
	// The reader needs to be read completely for the pull operation to complete.
	//
	// Displaying a download bar is one way to achieve the wait for the reader to be fully read.
	// NB: without reading the entire ReadCloser - i.e. the response over the network as it's being streamed
	// we need to set the max value to `-1` i.e. bring out the spinner
	bar := progressbar.NewOptions(-1,
		progressbar.OptionEnableColorCodes(true),
		progressbar.OptionSetWriter(ansi.NewAnsiStdout()),
		progressbar.OptionShowBytes(false),
		progressbar.OptionSetWidth(30),
		progressbar.OptionClearOnFinish(),
		progressbar.OptionSetDescription(fmt.Sprintf("[cyan][1/1][reset] [blue]pulling %s...[reset]",
			ContainerDisplayName(containerConf.Image))),
		progressbar.OptionThrottle(throttle),
		progressbar.OptionShowTotalBytes(true),
	)

	if _, err = io.Copy(bar, reader); err != nil {
		return err
	}
	logrus.Trace(bar.String())
	return bar.Close()
}

func (e *ContainerExecutor) createContainer(ctx context.Context, containerConfig *container.Config, hostConfig *container.HostConfig, job *Job) (container.CreateResponse, error) {
	platform, err := e.execContext.Container().Platform()
	if err != nil {
		return container.CreateResponse{}, err
	}

	resp, err := e.cc.ContainerCreate(ctx, containerConfig, hostConfig, nil, platform, "")
	if err != nil {
		if errdefs.IsNotFound(err) {
			if err := e.PullImage(ctx, containerConfig); err != nil {
				return container.CreateResponse{}, err
			}
			// Image pulled now create container
			return e.createContainer(ctx, containerConfig, hostConfig, job)
		}
		return container.CreateResponse{}, fmt.Errorf("%v\n%w", err, ErrContainerCreate)
	}
	logrus.Tracef("container (%s) found in docker cache", containerConfig.Image)
	return resp, nil
}

func (e *ContainerExecutor) execute(ctx context.Context, containerConfig *container.Config, hostConfig *container.HostConfig, job *Job) ([]byte, error) {
	// create local context for container tasks not bound to the parent
	executeCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// ensure we do a manual clean up of containers
	hostConfig.AutoRemove = false
	// createdContainer
	createdContainer, err := e.createContainer(executeCtx, containerConfig, hostConfig, job)
	if err != nil {
		return nil, fmt.Errorf("%v\n%w", err, ErrContainerCreate)
	}

	if err := e.cc.ContainerStart(executeCtx, createdContainer.ID, container.StartOptions{}); err != nil {
		return nil, fmt.Errorf("%v\n%w", err, ErrContainerStart)
	}

	// streamLogs
	errExecCh := make(chan error)
	doneReadingCh := make(chan struct{})
	if err = e.streamLogs(executeCtx, createdContainer.ID, errExecCh, doneReadingCh, job); err != nil {
		return nil, err
	}

	statusWaitCh, errWaitCh := e.cc.ContainerWait(executeCtx, createdContainer.ID, container.WaitConditionNotRunning)
	select {
	case err := <-errWaitCh:
		e.cleanupContainer(executeCtx, createdContainer.ID)
		if err != nil {
			return nil, fmt.Errorf("%v\n%w", err, ErrContainerWait)
		}
	case err := <-errExecCh:
		e.cleanupContainer(executeCtx, createdContainer.ID)
		if err != nil {
			return nil, err
		}
	case <-ctx.Done():
		e.cleanupContainer(executeCtx, createdContainer.ID)
		err := ctx.Err()
		if errors.Is(err, context.Canceled) {
			return []byte{}, nil
		}
		logrus.Tracef("execute ctx.Done err message: %v", err)
		return nil, err
	case <-statusWaitCh:
		// even though the container is technically finished
		// in some case the buffer might still be copied in to.
		// we need to make sure this blocks for maximum of 5 sec
		// or until it is done reading
		// now wait up to 1s for the drain to complete
		timer := time.NewTimer(1 * time.Second)
		defer timer.Stop()
		select {
		case <-doneReadingCh:
			logrus.Tracef("fully drained logs after exit")
		case <-timer.C:
			logrus.Tracef("timed out waiting on buffer to drain completely...")
		}
	}
	return []byte{}, e.checkExitStatus(executeCtx, createdContainer.ID)
}

// shell runs the interactive mode for a given context
func (e *ContainerExecutor) shell(ctx context.Context, containerConfig *container.Config, hostConfig *container.HostConfig, job *Job) ([]byte, error) {
	// only initialise the terminal size and FD interrogator here
	size, fd := e.termUtils.InitInteractiveTerminal()

	mutateShellContainerConfig(containerConfig)

	// Docker HostConfig.ConsoleSize uses [height, width].
	hostConfig.ConsoleSize = [2]uint{uint(size[1]), uint(size[0])}

	createdContainer, err := e.createContainer(ctx, containerConfig, hostConfig, job)
	if err != nil {
		return nil, err
	}

	// Attach to container stdio
	attachedResp, err := e.cc.ContainerAttach(ctx, createdContainer.ID, container.AttachOptions{
		Stream: true,
		Stdin:  true,
		Stdout: true,
		Stderr: true,
		Logs:   false,
	})
	if err != nil {
		return nil, fmt.Errorf("%w\n%v", ErrContainerAttach, err)
	}
	defer attachedResp.Close()

	// Set terminal to raw mode
	if e.termUtils.term.IsTerminal(fd) {
		logrus.Tracef("executor_container.shell: Making Terminal Raw")
		oldState, err := e.termUtils.term.MakeRaw(int(e.termUtils.stdInFd.Fd()))
		if err != nil {
			return nil, err
		}

		defer func() {
			_ = e.termUtils.term.Restore(int(e.termUtils.stdInFd.Fd()), oldState)
		}()
	}

	// Start container with a defined shell
	if err := e.cc.ContainerStart(ctx, createdContainer.ID, container.StartOptions{}); err != nil {
		return nil, fmt.Errorf("%v\n%w", err, ErrContainerStart)
	}

	sigCh := resizeSignal(fd)
	go func() {
		for range sigCh {
			logrus.Tracef("terminal window resized")
			e.resizeShellTty(ctx, createdContainer.ID, fd)
		}
	}()

	// Start copying stdin -> container Connection
	go func() {
		if _, err := io.Copy(attachedResp.Conn, job.Stdin); err != nil {
			logrus.Trace(err)
		}
	}()

	// container stdout and terminal/host -> stdout
	go func() {
		if _, err := io.Copy(job.Stdout, attachedResp.Conn); err != nil {
			logrus.Trace(err)
		}
	}()

	statusWaitCh, errWaitCh := e.cc.ContainerWait(ctx, createdContainer.ID, container.WaitConditionNotRunning)
	select {
	case err := <-errWaitCh:
		e.cleanupContainer(ctx, createdContainer.ID)
		if err != nil {
			return nil, fmt.Errorf("%v\n%w", err, ErrContainerWait)
		}
	case <-ctx.Done():
		// ctx is done (cancelled or deadline exceeded) — any Docker API calls
		// using it would fail immediately, so we use a fresh context for
		// cleanup only
		e.cleanupContainer(context.Background(), createdContainer.ID)
		if errors.Is(ctx.Err(), context.Canceled) {
			return []byte{}, nil
		}
		return nil, ctx.Err()
	case status := <-statusWaitCh:
		logrus.Trace("exiting container...")
		e.cleanupContainer(ctx, createdContainer.ID)
		if status.StatusCode != 0 {
			logrus.Debugf("shell container exited with non-zero exit code: %d", status.StatusCode)
			return []byte{}, interp.ExitStatus(uint8(status.StatusCode))
		}
	}
	return []byte{}, nil
}

func (e *ContainerExecutor) resizeShellTty(ctx context.Context, containerId string, fd int) {
	if e.termUtils.term.IsTerminal(fd) {
		tsize, err := e.termUtils.UpdateSize(fd)
		if err != nil {
			logrus.Tracef("resizeShellTty: failed to update terminal size: %v", err)
			return
		}

		err = e.cc.ContainerResize(ctx, containerId, container.ResizeOptions{
			Width:  uint(tsize[0]),
			Height: uint(tsize[1]),
		})

		if err != nil {
			logrus.Tracef("resizeShellTty: failed to resize the terminal: %s", err.Error())
			return
		}

		logrus.Tracef("resizeShellTty: resized the terminal to %dx%d", tsize[0], tsize[1])
	}
}

func (e *ContainerExecutor) streamLogs(ctx context.Context, containerId string, errCh chan<- error, doneReadingCh chan<- struct{}, job *Job) error {
	out, err := e.cc.ContainerLogs(ctx, containerId, container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Timestamps: false,
		Follow:     true,
	})
	if err != nil {
		return fmt.Errorf("%v\n%w", err, ErrContainerLogs)
	}

	go func() {
		defer out.Close()
		reader := bufio.NewReader(out)
		for {
			if _, err := stdcopy.StdCopy(job.Stdout, job.Stderr, reader); err != nil {
				// Handle EOF (when logs stop)
				// or reading from a closed socket after close
				if errors.Is(err, io.EOF) ||
					strings.Contains(err.Error(), "use of closed network connection") ||
					errors.Is(err, http.ErrBodyReadAfterClose) ||
					strings.Contains(err.Error(), "read on closed response body") {
					break
				}
				errCh <- fmt.Errorf("%w: %v", ErrContainerMultiplexedStdoutStream, err)
				return
			}
		}
		doneReadingCh <- struct{}{}
	}()
	return nil
}

func (e *ContainerExecutor) cleanupContainer(ctx context.Context, containerId string) {
	logrus.Debugf("container clean up (%s) stopping...", containerId)
	if err := e.cc.ContainerStop(ctx, containerId, container.StopOptions{
		Timeout: e.execContext.container.gracefulStopTime, // nil means 10s, can be configurable
		Signal:  "SIGINT",                                 // this is the default signal - SIGKILL is sent automatically after timeout expired
	}); err != nil {
		logrus.Debugf("container (%s) stopping error: %v", containerId, err)
	}
	logrus.Debugf("removing container (%s)...", containerId)
	if err := e.cc.ContainerRemove(ctx, containerId, container.RemoveOptions{
		Force:         true,
		RemoveVolumes: true,
	}); err != nil {
		logrus.Debugf("Failed to remove container (%s): %v", containerId, err)
	}
}

// checkExitStatus is called once a container runs to completion
// this can be an errored output or successful execution
//
// containers that have an error
func (e *ContainerExecutor) checkExitStatus(ctx context.Context, containerId string) error {
	resp, err := e.cc.ContainerInspect(ctx, containerId)
	logrus.Tracef("checkExitStatus: %v", resp)
	if err != nil {
		// as moby does not have properly typed errors
		// we need to fall back to string comparison in the error
		if errdefs.IsNotFound(err) || strings.Contains(err.Error(), "no such container") {
			logrus.Tracef("container %s was auto-removed; skipping exit code check", containerId)
			return nil
		}
		e.cleanupContainer(ctx, containerId)
		logrus.Debugf("%v: %v", ErrContainerLogs, err)
		return interp.ExitStatus(125)
	}

	e.cleanupContainer(ctx, containerId)
	if resp.State.ExitCode != 0 {
		logrus.Debugf("container image (%s) command %v failed with non-zero exit code", resp.Config.Image, resp.Config.Cmd)
		return interp.ExitStatus(uint8(resp.State.ExitCode))
	}
	return nil
}

// ContainerDisplayName returns a human-readable display name for a container based on its image name.
func ContainerDisplayName(c string) string {
	fromName := strings.LastIndex(c, "/")
	cn := c[fromName+1:]
	toSha := strings.Index(c, "@")
	if toSha >= 0 {
		cn = c[fromName+1 : toSha+16]
	}

	return cn
}
