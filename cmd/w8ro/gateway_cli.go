package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/gateway"
)

const (
	gatewayStatusPath             = "/healthz"
	maxGatewayStatusResponseBytes = 4_096
	gatewayStatusRequestTimeout   = 5 * time.Second
	unsupportedStateText          = "w8ro: unsupported_state\n" +
		"Use a compatible w8ro version to upgrade this state, or roll back to the previous compatible w8ro version.\n"
)

var errGatewayStatusUnavailable = errors.New("gateway_status_unavailable")

type gatewayCommandService interface {
	Serve(context.Context) error
}

type gatewayComposer interface {
	Compose(context.Context) (gatewayCommandService, error)
}

type gatewayStatusService interface {
	Probe(context.Context) (gatewayRuntimeStatus, error)
}

type gatewayStatusComposer interface {
	ComposeStatus(context.Context) (gatewayStatusService, error)
}

type gatewayCLIComposer interface {
	gatewayComposer
	gatewayStatusComposer
}

type gatewayRuntimeStatus struct {
	Status                     string
	Serving                    bool
	CompatibilityRevisionFloor uint64
	CompatibilityState         string
}

func (status gatewayRuntimeStatus) Validate() error {
	switch status.Status {
	case "starting", "ready", "degraded", "stopping":
	default:
		return errGatewayStatusUnavailable
	}
	switch status.CompatibilityState {
	case "baseline", "unavailable":
		if status.CompatibilityRevisionFloor != 0 {
			return errGatewayStatusUnavailable
		}
		return nil
	case "active", "fallback":
		if status.CompatibilityRevisionFloor == 0 {
			return errGatewayStatusUnavailable
		}
		return nil
	case "":
		if status.CompatibilityRevisionFloor != 0 {
			return errGatewayStatusUnavailable
		}
		return nil
	default:
		return errGatewayStatusUnavailable
	}
}

type gatewayStatusWire struct {
	Status                     *string `json:"status"`
	Serving                    *bool   `json:"serving"`
	CompatibilityRevisionFloor *uint64 `json:"compatibility_revision_floor"`
	CompatibilityState         *string `json:"compatibility_state"`
}

type gatewayStatusJSON struct {
	SchemaVersion              int    `json:"schema_version"`
	Status                     string `json:"status"`
	Serving                    bool   `json:"serving"`
	CompatibilityRevisionFloor uint64 `json:"compatibility_revision_floor"`
	CompatibilityState         string `json:"compatibility_state"`
}

type gatewayStatusHTTPClient struct {
	client  *http.Client
	address string
}

func runGatewayCLICommand(
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	composer gatewayCLIComposer,
) int {
	if code, handled := commandHelp("gateway", args, stdout, stderr); handled {
		return code
	}

	if validGatewayServeInvocation(args) {
		return runGatewayCommand(args, stderr, composer)
	}
	jsonOutput, validStatus := parseGatewayStatusInvocation(args)
	if !validStatus {
		return writeCommandUsage(stderr, "gateway", args)
	}
	if stdout == nil || stderr == nil || composer == nil {
		return 1
	}
	ctx := context.Background()
	service, err := composer.ComposeStatus(ctx)
	if err != nil || service == nil {
		return writeGatewayCommandError(stderr, codeRuntimeUnavailable, 1)
	}
	status, err := service.Probe(ctx)
	if err != nil || status.Validate() != nil {
		return writeGatewayCommandError(stderr, codeRuntimeUnavailable, 1)
	}
	var output []byte
	if jsonOutput {
		output, err = renderGatewayStatusJSON(status)
	} else {
		output, err = renderGatewayStatusText(status)
	}
	if err != nil {
		return writeGatewayCommandError(stderr, codeRuntimeUnavailable, 1)
	}
	written, err := stdout.Write(output)
	if err != nil || written != len(output) {
		return 1
	}
	return 0
}

func runGatewayCommand(
	args []string,
	stderr io.Writer,
	composer gatewayComposer,
) int {
	if !validGatewayServeInvocation(args) {
		return writeCommandUsage(stderr, "gateway", args)
	}
	if stderr == nil || composer == nil {
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	service, err := composer.Compose(ctx)
	if err != nil || service == nil {
		if errors.Is(err, errUnsupportedState) {
			return writeGatewayUnsupportedState(stderr)
		}
		if isBuildProfilesUnbound(err) {
			return writeBuildProfilesUnboundError(stderr, codeRuntimeUnavailable, 1)
		}
		return writeGatewayCommandError(stderr, codeRuntimeUnavailable, 1)
	}
	if err := service.Serve(ctx); err != nil {
		if errors.Is(err, gateway.ErrBindConflict) {
			return writeGatewayCommandError(
				stderr,
				gateway.ErrBindConflict.Error(),
				1,
			)
		}
		return writeGatewayCommandError(stderr, codeRuntimeUnavailable, 1)
	}
	return 0
}

func validGatewayServeInvocation(args []string) bool {
	return (len(args) == 1 && args[0] == "serve") ||
		(len(args) == 2 && args[0] == "serve" && args[1] == "--managed")
}

func parseGatewayStatusInvocation(args []string) (bool, bool) {
	if len(args) == 1 && args[0] == "status" {
		return false, true
	}
	if len(args) == 2 && args[0] == "status" && args[1] == "--json" {
		return true, true
	}
	return false, false
}

func renderGatewayStatusText(status gatewayRuntimeStatus) ([]byte, error) {
	if err := status.Validate(); err != nil {
		return nil, err
	}
	compState := status.CompatibilityState
	if compState == "" {
		compState = "unavailable"
	}
	return []byte(
		"gateway status=" + status.Status +
			" serving=" + strconv.FormatBool(status.Serving) +
			" compatibility_revision_floor=" + strconv.FormatUint(status.CompatibilityRevisionFloor, 10) +
			" compatibility_state=" + compState + "\n",
	), nil
}

func renderGatewayStatusJSON(status gatewayRuntimeStatus) ([]byte, error) {
	if err := status.Validate(); err != nil {
		return nil, err
	}
	compState := status.CompatibilityState
	if compState == "" {
		compState = "unavailable"
	}
	encoded, err := json.MarshalIndent(gatewayStatusJSON{
		SchemaVersion:              1,
		Status:                     status.Status,
		Serving:                    status.Serving,
		CompatibilityRevisionFloor: status.CompatibilityRevisionFloor,
		CompatibilityState:         compState,
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

func newGatewayStatusHTTPClient(
	roundTripper http.RoundTripper,
	timeout time.Duration,
	address string,
) (*gatewayStatusHTTPClient, error) {
	if roundTripper == nil || timeout <= 0 || address == "" {
		return nil, errGatewayStatusUnavailable
	}
	return &gatewayStatusHTTPClient{
		client: &http.Client{
			Transport: roundTripper,
			Timeout:   timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		address: address,
	}, nil
}

func newProductionGatewayStatusHTTPClient() (*gatewayStatusHTTPClient, error) {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok || transport == nil {
		return nil, errGatewayStatusUnavailable
	}
	loopback := transport.Clone()
	loopback.Proxy = nil
	return newGatewayStatusHTTPClient(
		loopback,
		gatewayStatusRequestTimeout,
		config.GatewayAddress(),
	)
}

// gatewayProbeClass is the internal classification of a single readiness
// probe. It separates explicit connection refusal from listener evidence and
// transport ambiguity; the public Probe surface keeps collapsing every
// non-accepted observation into errGatewayStatusUnavailable.
type gatewayProbeClass uint8

const (
	gatewayProbeValid gatewayProbeClass = iota + 1
	gatewayProbeRefused
	gatewayProbeInvalid
	gatewayProbeUnresolved
)

type gatewayProbeObservation struct {
	class  gatewayProbeClass
	status gatewayRuntimeStatus
}

func (client *gatewayStatusHTTPClient) Probe(
	ctx context.Context,
) (gatewayRuntimeStatus, error) {
	observation := client.inspect(ctx)
	if observation.class != gatewayProbeValid {
		return gatewayRuntimeStatus{}, errGatewayStatusUnavailable
	}
	return observation.status, nil
}

// inspect performs one bounded health probe and classifies the outcome:
// valid (accepted by the wire validator), refused (explicit connection
// refused), invalid (a response that violates the contract) and unresolved
// (timeout, reset, broken HTTP or any other transport ambiguity).
func (client *gatewayStatusHTTPClient) inspect(
	ctx context.Context,
) gatewayProbeObservation {
	if client == nil || client.client == nil ||
		ctx == nil || ctx.Err() != nil {
		return gatewayProbeObservation{class: gatewayProbeUnresolved}
	}
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		"http://"+client.address+gatewayStatusPath,
		nil,
	)
	if err != nil {
		return gatewayProbeObservation{class: gatewayProbeUnresolved}
	}
	response, err := client.client.Do(request)
	if err != nil || response == nil || response.Body == nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		if errors.Is(err, syscall.ECONNREFUSED) {
			return gatewayProbeObservation{class: gatewayProbeRefused}
		}
		return gatewayProbeObservation{class: gatewayProbeUnresolved}
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(
		response.Body,
		maxGatewayStatusResponseBytes+1,
	))
	defer clear(raw)
	if err != nil {
		return gatewayProbeObservation{class: gatewayProbeUnresolved}
	}
	if len(raw) > maxGatewayStatusResponseBytes {
		return gatewayProbeObservation{class: gatewayProbeInvalid}
	}
	var wire gatewayStatusWire
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&wire); err != nil ||
		wire.Status == nil || wire.Serving == nil {
		return gatewayProbeObservation{class: gatewayProbeInvalid}
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return gatewayProbeObservation{class: gatewayProbeInvalid}
	}
	var floor uint64
	var state string
	if wire.CompatibilityRevisionFloor == nil && wire.CompatibilityState == nil {
		floor = 0
		state = "unavailable"
	} else if wire.CompatibilityRevisionFloor != nil && wire.CompatibilityState != nil {
		s := *wire.CompatibilityState
		if s != "baseline" && s != "active" && s != "fallback" && s != "unavailable" {
			return gatewayProbeObservation{class: gatewayProbeInvalid}
		}
		floor = *wire.CompatibilityRevisionFloor
		state = s
	} else {
		return gatewayProbeObservation{class: gatewayProbeInvalid}
	}
	status := gatewayRuntimeStatus{
		Status:                     *wire.Status,
		Serving:                    *wire.Serving,
		CompatibilityRevisionFloor: floor,
		CompatibilityState:         state,
	}
	if status.Validate() != nil ||
		!validGatewayStatusHTTPResponse(response.StatusCode, status.Status) {
		return gatewayProbeObservation{class: gatewayProbeInvalid}
	}
	return gatewayProbeObservation{class: gatewayProbeValid, status: status}
}

func validGatewayStatusHTTPResponse(statusCode int, status string) bool {
	switch statusCode {
	case http.StatusOK:
		return status == "starting" || status == "ready" || status == "degraded"
	case http.StatusServiceUnavailable:
		return status == "stopping"
	default:
		return false
	}
}

func writeGatewayCommandError(writer io.Writer, code string, exitCode int) int {
	if writer == nil {
		return 1
	}
	value := "w8ro: " + code + "\n"
	written, err := io.WriteString(writer, value)
	if err != nil || written != len(value) {
		return 1
	}
	return exitCode
}

func writeGatewayUnsupportedState(writer io.Writer) int {
	if writer == nil {
		return 1
	}
	written, err := io.WriteString(writer, unsupportedStateText)
	if err != nil || written != len(unsupportedStateText) {
		return 1
	}
	return 1
}
