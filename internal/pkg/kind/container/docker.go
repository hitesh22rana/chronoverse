package container

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	"github.com/hitesh22rana/chronoverse/internal/pkg/terminalreason"
)

const (
	// containerStopTimeout is the default timeout for stopping a container.
	containerStopTimeout      = 2 * time.Second
	dockerDialTimeout         = 10 * time.Second
	dockerTLSHandshakeTimeout = 10 * time.Second
	dockerHealthCheckTimeout  = 10 * time.Second
	dockerIdleConnTimeout     = 30 * time.Second
	dockerMaxIdleConns        = 6

	// dockerLogStreamStdout / dockerLogStreamStderr label published log lines.
	dockerLogStreamStdout = "stdout"
	dockerLogStreamStderr = "stderr"

	// dockerLogScanBufferBytes is the initial line-scan buffer; longer lines grow
	// it up to dockerLogScanMaxLineBytes instead of reallocating per line.
	dockerLogScanBufferBytes = 64 << 10

	// dockerLogScanMaxLineBytes caps a published log line at 256 KiB, four times
	// bufio.MaxScanTokenSize, past which Scanner would end the stream in silence;
	// a longer line is reported. Content bound only: escaping can enlarge the record.
	dockerLogScanMaxLineBytes = 256 << 10

	// maxContainerLogStreamErrors is how many failures the demuxer and the two
	// scanners can publish. Buffers that wide never block a producer, so neither
	// a broken stream nor an abandoned consumer can strand the channel owner;
	// Execute adds one slot for its terminal failure.
	maxContainerLogStreamErrors = 3

	// capDropAll drops every Linux capability from workload containers.
	capDropAll = "ALL"

	// workloadNetworkICCOption/Driver/ICCOff describe the dedicated workload
	// bridge: tenant containers on it cannot reach each other.
	workloadNetworkICCOption = "com.docker.network.bridge.enable_icc"
	workloadNetworkDriver    = "bridge"
	workloadNetworkICCOff    = "false"

	// workloadNetworkBridgeName pins the kernel interface for firewall -i matching.
	// Fixed at creation: resolving it at apply time would deadlock fresh installs.
	workloadNetworkBridgeName       = "chronoverse-br"
	workloadNetworkBridgeNameOption = "com.docker.network.bridge.name"

	// dockerProxyTokenEnv / dockerProxyTokenHeader carry the shared Kubernetes
	// socket-proxy credential without changing the persisted endpoint URL.
	dockerProxyTokenEnv    = "DOCKER_PROXY_TOKEN"               //nolint:gosec // Environment-variable name, not a credential.
	dockerProxyTokenHeader = "X-Chronoverse-Docker-Proxy-Token" //nolint:gosec // Header name, not a credential.

	// platformNetwork is the Compose service network; workloads must never attach.
	platformNetwork = "chronoverse"

	// DefaultWorkloadNetwork is the ICC-disabled bridge every workload is pinned
	// to; created on demand.
	DefaultWorkloadNetwork = "chronoverse-workloads"

	// DefaultWorkloadSubnet pins the workload bridge to unrouted RFC 2544 space
	// so the fixed range never overlaps infra and the firewall can match it.
	DefaultWorkloadSubnet = "198.18.247.0/24"
)

// DockerProxyTLSConfig holds mTLS credentials for the per-node proxy on :2376.
// It is supplied via DockerWorkflowOption so callers can use the
// application's envconfig-based env management instead of direct os.Getenv
// checks inside the workflow package.
type DockerProxyTLSConfig struct {
	CAFile     string
	CertFile   string
	KeyFile    string
	ServerName string
}

// DockerWorkflow represents a Docker workflow.
type DockerWorkflow struct {
	*client.Client
	pullGroup        singleflight.Group
	resourceLimits   ResourceLimits
	dockerHost       string
	workloadNetwork  string
	workloadSubnet   string
	dockerProxyToken string
	dockerProxyTLS   DockerProxyTLSConfig
}

// ResourceLimits defines Docker resource limits applied to executed workload containers.
type ResourceLimits struct {
	MemoryBytes int64
	NanoCPUs    int64
	PidsLimit   int64
}

// State represents the observed state of a Docker container.
type State struct {
	ID       string
	Name     string
	Labels   map[string]string
	Running  bool
	ExitCode int
	Status   string
}

// DockerWorkflowOption configures a DockerWorkflow.
type DockerWorkflowOption func(*DockerWorkflow)

// WithResourceLimits configures resource limits for executed workload containers.
func WithResourceLimits(limits ResourceLimits) DockerWorkflowOption {
	return func(w *DockerWorkflow) {
		w.resourceLimits = limits
	}
}

// WithDockerHost configures the Docker daemon endpoint for this workflow.
func WithDockerHost(host string) DockerWorkflowOption {
	return func(w *DockerWorkflow) {
		w.dockerHost = host
	}
}

// WithWorkloadNetwork overrides the docker network workload containers are
// attached to. The network is created on demand if the daemon does not have
// it yet.
func WithWorkloadNetwork(name string) DockerWorkflowOption {
	return func(w *DockerWorkflow) {
		if name != "" {
			w.workloadNetwork = name
		}
	}
}

// WithWorkloadSubnet overrides the workload bridge CIDR; must match the host
// firewall rules. Empty keeps the default.
func WithWorkloadSubnet(cidr string) DockerWorkflowOption {
	return func(w *DockerWorkflow) {
		if cidr != "" {
			w.workloadSubnet = cidr
		}
	}
}

// WithDockerProxyTLS configures mTLS credentials for the per-node Docker
// proxy. The workload containers never receive these credentials; only the
// runtime-agent and worker processes use them.
func WithDockerProxyTLS(cfg DockerProxyTLSConfig) DockerWorkflowOption {
	return func(w *DockerWorkflow) {
		w.dockerProxyTLS = cfg
	}
}

// WithDockerProxyToken configures the shared bearer token for the Docker
// proxy. It is kept separate from the endpoint URL to avoid accidental
// disclosure in persisted job state.
func WithDockerProxyToken(token string) DockerWorkflowOption {
	return func(w *DockerWorkflow) {
		w.dockerProxyToken = token
	}
}

// newDockerProxyTLSConfig loads mTLS credentials for the per-node proxy on :2376.
func newDockerProxyTLSConfig(caFile, certFile, keyFile, serverName string) (*tls.Config, error) {
	if serverName == "" {
		return nil, errors.New("docker-proxy TLS server name is required")
	}
	if _, err := tls.LoadX509KeyPair(certFile, keyFile); err != nil {
		return nil, err
	}
	if _, err := loadDockerProxyCAPool(caFile); err != nil {
		return nil, err
	}

	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: serverName,
		// Verification is performed in VerifyConnection so the projected CA
		// bundle can rotate without restarting every cached Docker client.
		InsecureSkipVerify: true, //nolint:gosec // VerifyConnection performs hostname and chain verification with the current CA bundle.
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cert, err := tls.LoadX509KeyPair(certFile, keyFile)
			if err != nil {
				return nil, err
			}
			return &cert, nil
		},
		VerifyConnection: func(state tls.ConnectionState) error {
			return verifyDockerProxyConnection(&state, caFile, serverName)
		},
	}, nil
}

func loadDockerProxyCAPool(caFile string) (*x509.CertPool, error) {
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	caPool := x509.NewCertPool()
	if !caPool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("failed to append docker-proxy CA")
	}
	return caPool, nil
}

func verifyDockerProxyConnection(state *tls.ConnectionState, caFile, serverName string) error {
	if len(state.PeerCertificates) == 0 {
		return errors.New("docker-proxy did not present a server certificate")
	}
	roots, err := loadDockerProxyCAPool(caFile)
	if err != nil {
		return err
	}
	intermediates := x509.NewCertPool()
	for _, cert := range state.PeerCertificates[1:] {
		intermediates.AddCert(cert)
	}
	_, err = state.PeerCertificates[0].Verify(x509.VerifyOptions{
		DNSName:       serverName,
		Roots:         roots,
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	return err
}

// NewDockerWorkflow creates a new DockerWorkflow.
func NewDockerWorkflow(options ...DockerWorkflowOption) (*DockerWorkflow, error) {
	w := &DockerWorkflow{
		workloadNetwork:  DefaultWorkloadNetwork,
		workloadSubnet:   DefaultWorkloadSubnet,
		dockerProxyToken: os.Getenv(dockerProxyTokenEnv),
	}
	for _, option := range options {
		if option != nil {
			option(w)
		}
	}

	clientOptions := []client.Opt{client.FromEnv}
	if w.dockerHost != "" {
		clientOptions = append(clientOptions, client.WithHost(w.dockerHost))
	}
	if w.dockerProxyToken != "" {
		clientOptions = append(clientOptions, client.WithHTTPHeaders(map[string]string{
			dockerProxyTokenHeader: w.dockerProxyToken,
		}))
	}
	if w.dockerProxyTLS.CAFile != "" {
		if w.dockerProxyTLS.CertFile == "" || w.dockerProxyTLS.KeyFile == "" {
			return nil, status.Errorf(codes.Internal, "docker proxy TLS misconfigured: CA file set but cert/key missing")
		}
		tlsConfig, err := newDockerProxyTLSConfig(w.dockerProxyTLS.CAFile, w.dockerProxyTLS.CertFile, w.dockerProxyTLS.KeyFile, w.dockerProxyTLS.ServerName)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to load docker proxy TLS config: %v", err)
		}
		transport := &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   dockerDialTimeout,
				KeepAlive: dockerIdleConnTimeout,
			}).DialContext,
			MaxIdleConns:        dockerMaxIdleConns,
			IdleConnTimeout:     dockerIdleConnTimeout,
			TLSHandshakeTimeout: dockerTLSHandshakeTimeout,
			TLSClientConfig:     tlsConfig,
		}
		httpClient := &http.Client{
			Transport:     transport,
			CheckRedirect: client.CheckRedirect,
		}
		clientOptions = append(clientOptions, client.WithHTTPClient(httpClient))
	}
	cli, err := client.New(
		clientOptions...,
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to initialize docker client: %v", err)
	}

	w.Client = cli

	healthCtx, cancelHealth := context.WithTimeout(context.Background(), dockerHealthCheckTimeout)
	defer cancelHealth()
	if err := w.healthCheck(healthCtx); err != nil {
		// EndpointCache retries failed constructions per claim: close the ping
		// connection or persistent faults leak one connection per attempt.
		cli.Close()
		return nil, err
	}

	// No network work here: lifecycle-only clients (expired-lease recovery)
	// must construct even when the workload network is broken. Create enforces
	// isolation before every container creation.

	return w, nil
}

// ensureWorkloadNetwork idempotently creates the dedicated workload network
// (bridge, ICC disabled) when missing, then validates what the daemon created.
func (w *DockerWorkflow) ensureWorkloadNetwork(ctx context.Context) error {
	if err := validateWorkloadNetworkName(w.workloadNetwork); err != nil {
		return err
	}

	if inspected, err := w.Client.NetworkInspect(ctx, w.workloadNetwork, client.NetworkInspectOptions{}); err == nil {
		return w.validateWorkloadNetwork(w.workloadNetwork, &inspected.Network)
	} else if !cerrdefs.IsNotFound(err) {
		return status.Errorf(codes.Internal, "failed to inspect workload network %q: %v", w.workloadNetwork, err)
	}

	subnet, parseErr := netip.ParsePrefix(w.workloadSubnet)
	if parseErr != nil {
		return status.Errorf(codes.FailedPrecondition, "workload subnet %q is invalid: %v", w.workloadSubnet, parseErr)
	}
	if _, err := w.Client.NetworkCreate(ctx, w.workloadNetwork, client.NetworkCreateOptions{
		Driver: workloadNetworkDriver,
		Options: map[string]string{
			// Tenant containers on this network must not reach each other.
			workloadNetworkICCOption: workloadNetworkICCOff,
			// Pinned interface name for firewall -i matching.
			workloadNetworkBridgeNameOption: workloadNetworkBridgeName,
		},
		IPAM: &network.IPAM{
			Config: []network.IPAMConfig{{Subnet: subnet}},
		},
	}); err != nil {
		// Lost a create race (or the daemon reported the conflict with an
		// inconsistent status): accept the winner only if it is isolated.
		inspected, inspectErr := w.Client.NetworkInspect(ctx, w.workloadNetwork, client.NetworkInspectOptions{})
		if inspectErr != nil {
			return status.Errorf(codes.Internal, "failed to create workload network %q: %v", w.workloadNetwork, err)
		}
		return w.validateWorkloadNetwork(w.workloadNetwork, &inspected.Network)
	}

	// Verify the daemon honored the requested options (fail-closed).
	inspected, err := w.Client.NetworkInspect(ctx, w.workloadNetwork, client.NetworkInspectOptions{})
	if err != nil {
		return status.Errorf(codes.Internal, "failed to verify workload network %q after creation: %v", w.workloadNetwork, err)
	}
	return w.validateWorkloadNetwork(w.workloadNetwork, &inspected.Network)
}

// workloadNetworkNamePattern is the character class the k8s socket-proxy ACL
// accepts for network paths, so configured names stay portable between direct
// Docker and proxied Kubernetes daemons.
var workloadNetworkNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func validateWorkloadNetworkName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || trimmed != name {
		return status.Errorf(codes.FailedPrecondition, "workload network name %q is invalid", name)
	}
	normalized := strings.ToLower(trimmed)

	switch normalized {
	case network.NetworkDefault, network.NetworkHost, network.NetworkNone, network.NetworkBridge, network.NetworkNat, platformNetwork, "container":
		return status.Errorf(codes.FailedPrecondition, "workload network %q is reserved", name)
	}
	if strings.HasPrefix(normalized, "container:") {
		return status.Errorf(codes.FailedPrecondition, "workload network %q is a reserved container network mode", name)
	}
	if !workloadNetworkNamePattern.MatchString(trimmed) {
		return status.Errorf(codes.FailedPrecondition, "workload network name %q is invalid", name)
	}

	return nil
}

func (w *DockerWorkflow) validateWorkloadNetwork(configuredName string, inspected *network.Inspect) error {
	if err := validateWorkloadNetworkName(inspected.Name); err != nil {
		return status.Errorf(codes.FailedPrecondition, "workload network %q resolved to an unsafe network: %v", configuredName, err)
	}
	if inspected.Name != configuredName {
		return status.Errorf(codes.FailedPrecondition, "workload network %q resolved to unexpected network %q", configuredName, inspected.Name)
	}
	if inspected.Driver != workloadNetworkDriver {
		return status.Errorf(codes.FailedPrecondition, "workload network %q uses driver %q, want bridge", configuredName, inspected.Driver)
	}
	if inspected.Options[workloadNetworkICCOption] != workloadNetworkICCOff {
		return status.Errorf(codes.FailedPrecondition, "workload network %q does not disable inter-container communication", configuredName)
	}
	if inspected.Options[workloadNetworkBridgeNameOption] != workloadNetworkBridgeName {
		return status.Errorf(codes.FailedPrecondition, "workload network %q has unexpected bridge interface (firewall -i match would miss)", configuredName)
	}
	// Refuse subnets the firewall doesn't cover instead of silently bypassing it.
	if _, err := netip.ParsePrefix(w.workloadSubnet); err != nil {
		return status.Errorf(codes.FailedPrecondition, "workload subnet %q is invalid: %v", w.workloadSubnet, err)
	}
	// Exactly one IPAM range — the enforced subnet — and no IPv6: extra ranges
	// or a dual-stack pool would hand out addresses the firewall doesn't cover.
	if inspected.EnableIPv6 {
		return status.Errorf(codes.FailedPrecondition, "workload network %q must not enable IPv6", configuredName)
	}
	if len(inspected.IPAM.Config) != 1 || inspected.IPAM.Config[0].Subnet.String() != w.workloadSubnet {
		return status.Errorf(codes.FailedPrecondition, "workload network %q is not exactly on enforced subnet %q", configuredName, w.workloadSubnet)
	}
	return nil
}

func (w *DockerWorkflow) healthCheck(ctx context.Context) error {
	if _, err := w.Client.Ping(ctx, client.PingOptions{}); err != nil {
		return status.Errorf(codes.Internal, "failed to ping docker client: %v", err)
	}

	return nil
}

// Healthy checks whether the configured Docker daemon is reachable.
func (w *DockerWorkflow) Healthy(ctx context.Context) error {
	return w.healthCheck(ctx)
}

// DockerHost returns the Docker daemon host configured for this client.
func (w *DockerWorkflow) DockerHost() string {
	return w.Client.DaemonHost()
}

var errConfiguredExecutionTimeout = errors.New("configured container execution timeout")

func (w *DockerWorkflow) watchContainer(
	ctx context.Context,
	timeout time.Duration,
	containerID string,
	retainLogs bool,
) (
	logStream <-chan *jobsmodel.JobLog,
	errorStream <-chan error,
) {
	logs := make(chan *jobsmodel.JobLog)
	// Sized for every stream failure plus one terminal result, so neither blocks
	// on a consumer that stopped draining. The terminal result is sent
	// unconditionally: a caller that canceled still needs to learn why it ended.
	errs := make(chan error, maxContainerLogStreamErrors+1)

	timeoutCtx, cancel := context.WithTimeoutCause(ctx, timeout, errConfiguredExecutionTimeout)

	go func() {
		defer close(logs)
		defer close(errs)
		defer cancel()

		waitResult := w.Client.ContainerWait(timeoutCtx, containerID, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
		statusCh, waitErrCh := waitResult.Result, waitResult.Error
		waitReceived := false
		defer func() {
			cancel()
			if !waitReceived {
				// The pinned SDK sends one message and its result send is unbuffered.
				// Consume it even after cancellation so its sender can close the body.
				select {
				case <-statusCh:
				case <-waitErrCh: //nolint:errcheck // Outcome was already published; receive only releases SDK teardown.
				}
			}
		}()

		logsDone := make(chan struct{})
		if retainLogs {
			go func() {
				defer close(logsDone)
				w.streamContainerLogs(timeoutCtx, containerID, logs, errs, true)
			}()
		} else {
			// Retention disabled: never attach the log stream. Exit and
			// timeout still come from ContainerWait alone; the daemon's own
			// log driver owns container output the workload writes.
			close(logsDone)
		}

		// The stream goroutine is the only other publisher on logs and errs, so it
		// must be finished before the deferred closes run; canceling first bounds
		// the join by aborting the daemon read.
		stopLogStream := func() {
			cancel()
			<-logsDone
		}

		select {
		case <-timeoutCtx.Done():
			w.publishExecutionFailure(timeoutCtx, containerID, errs, nil)

			stopLogStream()
			return

		case err := <-waitErrCh:
			waitReceived = true
			// Missing/error waits cannot authorize success. Capture context before
			// self-canceling so teardown cannot change the failure attribution.
			w.publishExecutionFailure(timeoutCtx, containerID, errs, err)

			stopLogStream()
			return

		case containerStatus := <-statusCh:
			waitReceived = true
			if containerStatus.Error != nil {
				message := containerStatus.Error.Message
				if message == "" {
					message = "unspecified daemon error"
				}
				w.publishExecutionFailure(timeoutCtx, containerID, errs,
					fmt.Errorf("container wait failed (status %d): %s", containerStatus.StatusCode, message))
				stopLogStream()
				return
			}
			// A normal received exit stays authoritative if cancellation ends tail
			// log drain. The context-aware reader/sends still bound this join.
			<-logsDone

			if containerStatus.StatusCode != 0 {
				errs <- terminalreason.Wrap(terminalreason.NonZeroExit, status.Errorf(codes.Aborted, "container exited with non-zero code: %d", containerStatus.StatusCode))
			}
		}
	}()

	return logs, errs
}

// publishExecutionFailure reports the terminal cause before bounded cleanup.
func (w *DockerWorkflow) publishExecutionFailure(ctx context.Context, containerID string, errs chan<- error, waitErr error) {
	contextErr := ctx.Err()
	// A received wait failure remains diagnostic evidence when context wins policy.
	// Render it as text only; executor rendering bounds and sanitizes persistence.
	waitDiagnostic := ""
	if contextErr != nil && waitErr != nil {
		waitDiagnostic = fmt.Sprintf("; received wait failure: %v", waitErr)
	}
	switch {
	case errors.Is(contextErr, context.DeadlineExceeded):
		if errors.Is(context.Cause(ctx), errConfiguredExecutionTimeout) {
			errs <- terminalreason.Wrap(terminalreason.TimeLimitExceeded, status.Errorf(codes.DeadlineExceeded, "container execution timed out: %v%s", contextErr, waitDiagnostic))
		} else {
			errs <- status.Errorf(codes.DeadlineExceeded, "container execution context deadline exceeded: %v%s", contextErr, waitDiagnostic)
		}
	case errors.Is(contextErr, context.Canceled):
		errs <- status.Errorf(codes.Canceled, "container execution canceled: %v%s", contextErr, waitDiagnostic)
	default:
		errs <- status.Errorf(codes.Aborted, "container execution error: %v", waitErr)
		return
	}

	stopTimeout := int(containerStopTimeout.Seconds())
	stopCtx, stopCancel := context.WithTimeout(context.Background(), dockerHealthCheckTimeout)
	defer stopCancel()
	//nolint:errcheck,contextcheck // Terminal failure is already published; cleanup must outlive the canceled execution.
	_, _ = w.Client.ContainerStop(stopCtx, containerID, client.ContainerStopOptions{Timeout: &stopTimeout})
}

func (w *DockerWorkflow) hostConfig(retainLogs bool) *container.HostConfig {
	// Workload isolation: dedicated network, no capabilities, no privilege
	// escalation, read-only rootfs with a writable /tmp.
	networkMode := DefaultWorkloadNetwork
	if w.workloadNetwork != "" {
		networkMode = w.workloadNetwork
	}

	hostConfig := &container.HostConfig{
		AutoRemove:     false,
		NetworkMode:    container.NetworkMode(networkMode),
		CapDrop:        []string{capDropAll},
		SecurityOpt:    []string{"no-new-privileges"},
		ReadonlyRootfs: true,
		Tmpfs: map[string]string{
			"/tmp": "rw,nosuid,size=256m",
		},
		IpcMode: container.IPCModePrivate,
	}
	resources := container.Resources{}
	if w.resourceLimits.MemoryBytes > 0 {
		resources.Memory = w.resourceLimits.MemoryBytes
	}
	if w.resourceLimits.NanoCPUs > 0 {
		resources.NanoCPUs = w.resourceLimits.NanoCPUs
	}
	if w.resourceLimits.PidsLimit > 0 {
		pidsLimit := w.resourceLimits.PidsLimit
		resources.PidsLimit = &pidsLimit
	}
	hostConfig.Resources = resources
	if !retainLogs {
		// Discard at the daemon: no log buffering in memory or on disk for
		// output no Chronoverse path may read back.
		hostConfig.LogConfig = container.LogConfig{Type: "none"}
	}

	return hostConfig
}

// Logs replays the retained logs for a container.
func (w *DockerWorkflow) Logs(ctx context.Context, containerID string) (logs <-chan *jobsmodel.JobLog, errs <-chan error, err error) {
	if healthErr := w.healthCheck(ctx); healthErr != nil {
		return nil, nil, healthErr
	}

	logsCh := make(chan *jobsmodel.JobLog)
	// Wide enough for every stream failure the demuxer and both scanners
	// can publish, so the forwarder never blocks on its own errors.
	errsCh := make(chan error, maxContainerLogStreamErrors)

	go func() {
		defer close(logsCh)
		defer close(errsCh)

		w.streamContainerLogs(ctx, containerID, logsCh, errsCh, false)
	}()

	return logsCh, errsCh, nil
}

// containerLogLine is one demuxed container log line awaiting publication.
type containerLogLine struct {
	stream  string
	message string
}

// streamContainerLogs streams container logs and properly demuxes stdout/stderr.
//
// It is the only allocator of sequence numbers, so every line gets a unique,
// contiguous, zero-based sequence however the two streams interleave. Every send
// selects on ctx and the daemon read is aborted on ctx, so it always returns:
// callers that own the channels may join it before closing them.
func (w *DockerWorkflow) streamContainerLogs(
	ctx context.Context,
	containerID string,
	logCh chan<- *jobsmodel.JobLog,
	errs chan<- error,
	follow bool,
) {
	reader, err := w.Client.ContainerLogs(ctx, containerID, client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     follow,
	})
	if err != nil {
		logErr := containerLogRequestError(err)
		if follow && status.Code(logErr) == codes.NotFound {
			logErr = terminalreason.Wrap(terminalreason.SystemError, logErr)
		}
		publishContainerLogError(ctx, errs, logErr)
		return
	}
	defer reader.Close()

	// Abort the daemon body read on cancellation instead of waiting it out.
	stopReaderOnCancel := context.AfterFunc(ctx, func() {
		_ = reader.Close()
	})
	defer stopReaderOnCancel()

	stdoutReader, stdoutWriter := io.Pipe()
	stderrReader, stderrWriter := io.Pipe()
	// Closing the readers releases a demuxer write, so an early-stopping
	// scanner cannot strand the writer.
	defer stdoutReader.Close()
	defer stderrReader.Close()

	lines := make(chan containerLogLine)
	streamErrs := make(chan error, maxContainerLogStreamErrors)

	var producers sync.WaitGroup
	producers.Go(func() {
		defer stdoutWriter.Close()
		defer stderrWriter.Close()

		if _, err := stdcopy.StdCopy(stdoutWriter, stderrWriter, reader); err != nil {
			publishContainerLogError(ctx, streamErrs, containerLogReadError(ctx, err))
		}
	})
	producers.Go(func() {
		scanContainerLogStream(ctx, stdoutReader, dockerLogStreamStdout, lines, streamErrs)
	})
	producers.Go(func() {
		scanContainerLogStream(ctx, stderrReader, dockerLogStreamStderr, lines, streamErrs)
	})
	// Closed only once every producer returned, so no send can race the close.
	go func() {
		producers.Wait()
		close(lines)
		close(streamErrs)
	}()

	var sequenceNum uint32
	for lines != nil || streamErrs != nil {
		select {
		case line, ok := <-lines:
			if !ok {
				lines = nil
				continue
			}

			select {
			case logCh <- &jobsmodel.JobLog{
				Timestamp:   time.Now(),
				Message:     line.message,
				SequenceNum: sequenceNum,
				Stream:      line.stream,
			}:
				sequenceNum++
			case <-ctx.Done():
				return
			}
		case streamErr, ok := <-streamErrs:
			if !ok {
				streamErrs = nil
				continue
			}
			publishContainerLogError(ctx, errs, streamErr)
		case <-ctx.Done():
			return
		}
	}
}

// scanContainerLogStream publishes every nonblank line of one demuxed stream.
//
// The scanner error is published, not discarded: an unreadable line must surface
// as a failure rather than end the stream in silence. A line past the cap is a
// different condition, and is reported as a log line instead of an error: it says
// nothing about whether the workload succeeded, so failing the execution over it
// would blame the user for output the platform declined to carry.
func scanContainerLogStream(ctx context.Context, stream *io.PipeReader, name string, lines chan<- containerLogLine, errs chan<- error) {
	// Abandoning this stream must not abandon the other one. Closing the reader
	// would fail the demultiplexer's next write and end both, so the rest of this
	// stream is read to the void instead: the demuxer stays up and the other
	// stream keeps draining. It ends when the daemon stream does, or on cancellation,
	// which aborts the read.
	defer func() {
		//nolint:errcheck // The bytes are discarded by design; only the read matters.
		_, _ = io.Copy(io.Discard, stream)
		_ = stream.Close()
	}()

	scanner := bufio.NewScanner(stream)
	// Room for the cap plus the longest terminator bufio can meet (bare LF, or a
	// CRLF whose CR it strips), which it counts against its maximum. Tokens over
	// the cap are rejected below: an unterminated EOF line has no terminator.
	scanner.Buffer(make([]byte, 0, dockerLogScanBufferBytes), dockerLogScanMaxLineBytes+2)

	for scanner.Scan() {
		message := scanner.Text()
		if len(message) > dockerLogScanMaxLineBytes {
			publishContainerLogLine(ctx, lines, containerLogOversizedLine(name))
			return
		}

		// A blank line carries nothing and must not consume a sequence number.
		if message == "" {
			continue
		}

		if !publishContainerLogLine(ctx, lines, containerLogLine{stream: name, message: message}) {
			return
		}
	}

	if err := scanner.Err(); err != nil {
		// bufio cannot resume after refusing a token, so an oversized line ends
		// this stream; it is reported the same way an oversized token is.
		if errors.Is(err, bufio.ErrTooLong) {
			publishContainerLogLine(ctx, lines, containerLogOversizedLine(name))
			return
		}

		publishContainerLogError(ctx, errs, status.Errorf(codes.Aborted, "failed to read container logs: %s stream: %v", name, err))
	}
}

// publishContainerLogLine delivers one line unless ctx is already done, so a
// scanner never parks on a consumer that stopped draining. It reports whether
// the line was handed over.
func publishContainerLogLine(ctx context.Context, lines chan<- containerLogLine, line containerLogLine) bool {
	select {
	case lines <- line:
		return true
	case <-ctx.Done():
		return false
	}
}

// publishContainerLogError delivers a stream failure unless ctx is already done,
// checked first so cancellation cannot race the send into a ready buffer and turn
// a caller-closed reader into a reported failure. The select covers cancellation
// arriving mid-publication, and a blocked send stays the fallback for a caller that
// abandoned the channel, so the publisher can always be joined.
func publishContainerLogError(ctx context.Context, errs chan<- error, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}

	select {
	case errs <- err:
	case <-ctx.Done():
	}
}

// containerLogRequestError classifies a failure to open the daemon log stream.
func containerLogRequestError(err error) error {
	switch {
	case cerrdefs.IsNotFound(err):
		return status.Errorf(codes.NotFound, "container not found: %v", err)
	case client.IsErrConnectionFailed(err):
		return status.Errorf(codes.Unavailable, "docker daemon unavailable: %v", err)
	default:
		return status.Errorf(codes.Aborted, "failed to get container logs: %v", err)
	}
}

// containerLogReadError classifies a demultiplexing failure, returning nil when
// the stream simply ended. Every remaining failure is Aborted: the demultiplexer
// reads the response body, so its errors are read, framing, or pipe failures, and
// a refused dial surfaces from ContainerLogs instead. Only the request path can
// carry client.IsErrConnectionFailed, and containerLogRequestError classifies it.
func containerLogReadError(ctx context.Context, err error) error {
	if isContainerLogStreamEnd(ctx, err) {
		return nil
	}

	return status.Errorf(codes.Aborted, "failed to read container logs: %v", err)
}

// isContainerLogStreamEnd reports whether the demuxer stopped because the stream
// or the caller's context ended, neither of which is a failure to report.
func isContainerLogStreamEnd(ctx context.Context, err error) bool {
	return errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrClosedPipe) ||
		ctx.Err() != nil ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

// containerLogOversizedLine is published in place of a line past the content cap,
// naming the stream and the limit so a truncated run stays distinguishable from a
// quiet one. It is a log line rather than a failure because the demultiplexer
// cannot resume past the refused line: the rest of this stream is dropped with it,
// which the message states, while the other stream drains to its own end. Either
// way the workload's own outcome is unaffected.
func containerLogOversizedLine(stream string) containerLogLine {
	return containerLogLine{
		stream: stream,
		message: fmt.Sprintf(
			"[chronoverse] %s log line exceeds the %d byte limit; the line and the rest of this stream were dropped",
			stream,
			dockerLogScanMaxLineBytes,
		),
	}
}

// Build pulls an image from the registry, required for the image to be available locally.
func (w *DockerWorkflow) Build(ctx context.Context, imageName string) error {
	if err := w.healthCheck(ctx); err != nil {
		return err
	}

	resultCh := w.pullGroup.DoChan(imageName, func() (any, error) {
		if _, err := w.Client.ImageInspect(ctx, imageName); err == nil {
			return struct{}{}, nil
		} else if !cerrdefs.IsNotFound(err) {
			return nil, dockerImageInspectError(err)
		}

		out, err := w.Client.ImagePull(ctx, imageName, client.ImagePullOptions{})
		if err != nil {
			return nil, dockerImagePullError(ctx, err)
		}
		defer out.Close()

		// Read the output to completion so the pulled image is registered locally.
		if _, err = io.Copy(io.Discard, out); err != nil {
			return nil, dockerImagePullError(ctx, err)
		}

		return struct{}{}, nil
	})

	select {
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return status.Error(codes.DeadlineExceeded, ctx.Err().Error())
		}

		return status.Error(codes.Canceled, ctx.Err().Error())
	case result := <-resultCh:
		return result.Err
	}
}

// ImageExists reports whether an image is already available in the local Docker daemon.
func (w *DockerWorkflow) ImageExists(ctx context.Context, imageName string) (bool, error) {
	if err := w.healthCheck(ctx); err != nil {
		return false, err
	}

	if _, err := w.Client.ImageInspect(ctx, imageName); err == nil {
		return true, nil
	} else if !cerrdefs.IsNotFound(err) {
		return false, dockerImageInspectError(err)
	}

	return false, nil
}

// ResolveImageDigest ensures an image can be resolved and returns an immutable image reference.
func (w *DockerWorkflow) ResolveImageDigest(
	ctx context.Context,
	imageName string,
) (
	resolvedImageRef,
	resolvedImageDigest string,
	err error,
) {
	alreadyDigested := strings.Contains(imageName, "@sha256:")
	if buildErr := w.Build(ctx, imageName); buildErr != nil {
		return imageName, "", buildErr
	}
	inspect, err := w.Client.ImageInspect(ctx, imageName)
	if err != nil {
		return imageName, "", dockerImageInspectError(err)
	}
	if alreadyDigested {
		return imageName, imageName, nil
	}
	resolvedDigest, err := matchingRepositoryDigest(imageName, inspect.RepoDigests)
	if err != nil {
		return imageName, "", err
	}
	return imageName, resolvedDigest, nil
}

func matchingRepositoryDigest(imageName string, repoDigests []string) (string, error) {
	requestedRef, err := reference.ParseNormalizedNamed(imageName)
	if err != nil {
		return "", status.Errorf(codes.InvalidArgument, "invalid image reference %s: %v", imageName, err)
	}
	requestedRepo := reference.TrimNamed(requestedRef).Name()

	for _, repoDigest := range repoDigests {
		if repoDigest == "" {
			continue
		}
		candidateRef, err := reference.ParseNormalizedNamed(repoDigest)
		if err != nil {
			continue
		}
		if reference.TrimNamed(candidateRef).Name() == requestedRepo {
			return repoDigest, nil
		}
	}
	return "", status.Errorf(codes.FailedPrecondition, "image %s has no matching repository digest; use a registry-pullable image", imageName)
}

// dockerImagePullError distinguishes rejected image requests from runtime/transport faults.
func dockerImagePullError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return status.FromContextError(ctxErr).Err()
	}
	code := codes.Unavailable
	userFailure := false
	switch {
	case errors.Is(err, context.Canceled), cerrdefs.IsCanceled(err):
		code = codes.Canceled
	case errors.Is(err, context.DeadlineExceeded), cerrdefs.IsDeadlineExceeded(err):
		code = codes.DeadlineExceeded
	case cerrdefs.IsInvalidArgument(err):
		code, userFailure = codes.InvalidArgument, true
	case cerrdefs.IsNotFound(err):
		code, userFailure = codes.NotFound, true
	case cerrdefs.IsUnauthorized(err):
		code, userFailure = codes.Unauthenticated, true
	case cerrdefs.IsPermissionDenied(err):
		code, userFailure = codes.PermissionDenied, true
	case cerrdefs.IsResourceExhausted(err):
		code = codes.ResourceExhausted
	case cerrdefs.IsInternal(err):
		code = codes.Internal
	}
	failure := status.Errorf(code, "failed to pull image: %v", err)
	if userFailure {
		return terminalreason.Wrap(terminalreason.ImagePullFailed, failure)
	}
	return failure
}

func dockerImageInspectError(err error) error {
	code := codes.Aborted
	switch {
	case cerrdefs.IsInvalidArgument(err):
		code = codes.InvalidArgument
	case cerrdefs.IsUnavailable(err):
		code = codes.Unavailable
	case cerrdefs.IsDeadlineExceeded(err):
		code = codes.DeadlineExceeded
	case cerrdefs.IsCanceled(err):
		code = codes.Canceled
	case cerrdefs.IsInternal(err):
		code = codes.Internal
	}

	return status.Errorf(code, "failed to inspect image: %v", err)
}

// Inspect returns the current Docker state for a container.
func (w *DockerWorkflow) Inspect(ctx context.Context, containerID string) (*State, error) {
	if err := w.healthCheck(ctx); err != nil {
		return nil, err
	}

	data, err := w.Client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "container not found: %v", err)
		}
		if client.IsErrConnectionFailed(err) {
			return nil, status.Errorf(codes.Unavailable, "docker daemon unavailable: %v", err)
		}
		return nil, status.Errorf(codes.Aborted, "failed to inspect container %s: %v", containerID, err)
	}
	if data.Container.State == nil {
		return nil, status.Errorf(codes.Aborted, "container %s has no state", containerID)
	}

	var labels map[string]string
	if data.Container.Config != nil {
		labels = data.Container.Config.Labels
	}
	return &State{
		ID: data.Container.ID, Name: data.Container.Name, Labels: labels,
		Running:  data.Container.State.Running,
		ExitCode: data.Container.State.ExitCode,
		Status:   string(data.Container.State.Status),
	}, nil
}

// Remove deletes a stopped container and ignores containers that are already gone.
func (w *DockerWorkflow) Remove(ctx context.Context, containerID string) error {
	if !fullContainerID.MatchString(containerID) {
		return status.Error(codes.InvalidArgument, "container mutation requires a full immutable container id")
	}
	if _, err := w.Client.ContainerRemove(ctx, containerID, client.ContainerRemoveOptions{
		RemoveVolumes: true,
		Force:         true,
	}); err != nil {
		if cerrdefs.IsNotFound(err) {
			return nil
		}
		if client.IsErrConnectionFailed(err) {
			return status.Errorf(codes.Unavailable, "docker daemon unavailable: %v", err)
		}
		return status.Errorf(codes.Aborted, "failed to remove container %s: %v", containerID, err)
	}

	return nil
}

// Terminate stops a running container by its unique containerID.
func (w *DockerWorkflow) Terminate(ctx context.Context, containerID string) error {
	if !fullContainerID.MatchString(containerID) {
		return status.Error(codes.InvalidArgument, "container mutation requires a full immutable container id")
	}
	if err := w.healthCheck(ctx); err != nil {
		return err
	}

	stopTimeout := int(containerStopTimeout.Seconds())
	if _, err := w.Client.ContainerStop(ctx, containerID, client.ContainerStopOptions{
		Timeout: &stopTimeout,
	}); err != nil {
		if cerrdefs.IsNotFound(err) {
			return nil
		}
		if client.IsErrConnectionFailed(err) {
			return status.Errorf(codes.Unavailable, "docker daemon unavailable: %v", err)
		}
		return status.Errorf(codes.Aborted, "failed to stop container %s: %v", containerID, err)
	}

	return nil
}
