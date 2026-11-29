package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"github.com/abenzerps/w8ro/internal/tui"
)

type tuiServiceStatusSource interface {
	Status(context.Context) (w8runtime.StatusReport, error)
}

type tuiServiceStatusAdapter struct {
	source tuiServiceStatusSource
}

func (adapter tuiServiceStatusAdapter) ReadServiceStatus(
	ctx context.Context,
) (tui.ServiceStatus, error) {
	if adapter.source == nil || ctx == nil || ctx.Err() != nil {
		return 0, errTUIFactUnavailable
	}
	report, err := adapter.source.Status(ctx)
	if err != nil {
		return 0, errTUIFactUnavailable
	}
	switch report.Lifecycle {
	case w8runtime.StatusInstalledLoadedRunning:
		return tui.ServiceStatusRunning, nil
	case w8runtime.StatusInstalledLoadedNotRunning:
		return tui.ServiceStatusInstalledNotRunning, nil
	case w8runtime.StatusInstalledNotLoaded:
		return tui.ServiceStatusInstalledNotLoaded, nil
	case w8runtime.StatusNotInstalled:
		return tui.ServiceStatusNotInstalled, nil
	default:
		return 0, errTUIFactUnavailable
	}
}

type unavailableTUIServiceStatus struct{}

func (unavailableTUIServiceStatus) ReadServiceStatus(
	context.Context,
) (tui.ServiceStatus, error) {
	return 0, errTUIFactUnavailable
}

type tuiSetupReadinessAdapter struct {
	source setupCommandService
}

func (adapter tuiSetupReadinessAdapter) ReadSetupReadiness(
	ctx context.Context,
) (tui.SetupReadiness, error) {
	overview, err := evaluateSetupFromService(ctx, adapter.source)
	if err != nil {
		return tui.SetupReadiness{}, err
	}
	return overview.Readiness, nil
}

type unavailableTUISetupReadiness struct{}

func (unavailableTUISetupReadiness) ReadSetupReadiness(
	context.Context,
) (tui.SetupReadiness, error) {
	return tui.SetupReadiness{}, errTUIFactUnavailable
}

type tuiServiceActionsAdapter struct {
	source serviceCommandService
	home   string
}

func (adapter tuiServiceActionsAdapter) ExecuteServiceAction(
	ctx context.Context,
	action tui.ServiceAction,
) (outcome tui.ServiceActionOutcome) {
	if adapter.source == nil || ctx == nil || ctx.Err() != nil {
		return tui.ServiceActionUnavailable
	}
	if action < tui.ServiceActionInstall || action > tui.ServiceActionUninstall {
		return tui.ServiceActionInvalid
	}
	if adapter.home == "" {
		return tui.ServiceActionUnavailable
	}
	ctx, _ = fsperm.ForOperation(ctx, uint32(os.Geteuid())) //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
	lease, lockErr := lifecycle.Acquire(ctx, adapter.home)
	if lockErr != nil {
		if lifecycle.ErrorCode(lockErr) == "busy" {
			return tui.ServiceActionBusy
		}
		return tui.ServiceActionUnavailable
	}
	defer func() {
		if err := lease.Close(); err != nil {
			outcome = tui.ServiceActionUncertain
		}
	}()
	var result w8runtime.Result
	var err error
	switch action {
	case tui.ServiceActionInstall:
		result, err = adapter.source.Install(ctx)
	case tui.ServiceActionStart:
		result, err = adapter.source.Start(ctx)
	case tui.ServiceActionStop:
		result, err = adapter.source.Stop(ctx)
	case tui.ServiceActionRestart:
		result, err = adapter.source.Restart(ctx)
	case tui.ServiceActionUninstall:
		result, err = adapter.source.Uninstall(ctx)
	default:
		return tui.ServiceActionInvalid
	}
	if err != nil {
		return tuiServiceErrorOutcome(err)
	}
	switch result.Outcome {
	case w8runtime.OutcomeInstalled:
		return tui.ServiceActionInstalled
	case w8runtime.OutcomeAlreadyInstalled:
		return tui.ServiceActionAlreadyInstalled
	case w8runtime.OutcomeStarted:
		return tui.ServiceActionStarted
	case w8runtime.OutcomeAlreadyRunning:
		return tui.ServiceActionAlreadyRunning
	case w8runtime.OutcomeStopped:
		return tui.ServiceActionStopped
	case w8runtime.OutcomeAlreadyStopped:
		return tui.ServiceActionAlreadyStopped
	case w8runtime.OutcomeRestarted:
		return tui.ServiceActionRestarted
	case w8runtime.OutcomeUninstalled:
		return tui.ServiceActionUninstalled
	case w8runtime.OutcomeAlreadyUninstalled:
		return tui.ServiceActionAlreadyUninstalled
	default:
		return tui.ServiceActionUnavailable
	}
}

func tuiServiceErrorOutcome(err error) tui.ServiceActionOutcome {
	var runtimeError *w8runtime.Error
	if !errors.As(err, &runtimeError) {
		return tui.ServiceActionUnavailable
	}
	switch runtimeError.Code() {
	case w8runtime.CodeInvalid:
		return tui.ServiceActionInvalid
	case w8runtime.CodeUnsupported:
		return tui.ServiceActionUnsupported
	case w8runtime.CodeUnavailable:
		return tui.ServiceActionUnavailable
	case w8runtime.CodeConflict:
		return tui.ServiceActionConflict
	case w8runtime.CodeCommandFailed:
		return tui.ServiceActionCommandFailed
	case w8runtime.CodeUncertain:
		return tui.ServiceActionUncertain
	default:
		return tui.ServiceActionUnavailable
	}
}

type unavailableTUIServiceActions struct{}

func (unavailableTUIServiceActions) ExecuteServiceAction(
	context.Context,
	tui.ServiceAction,
) tui.ServiceActionOutcome {
	return tui.ServiceActionUnavailable
}

type unavailableTUIAvailability struct{}

func (unavailableTUIAvailability) AvailableAccountCount(
	context.Context,
) (int, error) {
	return 0, errTUIFactUnavailable
}

type tuiDiagnosticsSource interface {
	Report(context.Context) (app.DoctorReport, error)
}

type tuiDiagnosticsAdapter struct {
	source tuiDiagnosticsSource
}

func (adapter tuiDiagnosticsAdapter) ReadDiagnostics(
	ctx context.Context,
) (tui.DiagnosticsReport, error) {
	if adapter.source == nil || ctx == nil || ctx.Err() != nil {
		return tui.DiagnosticsReport{}, errTUIFactUnavailable
	}
	report, err := adapter.source.Report(ctx)
	if err != nil {
		return tui.DiagnosticsReport{}, errTUIFactUnavailable
	}
	presented := tui.DiagnosticsReport{
		Status: report.Status(),
		Groups: make([]tui.DiagnosticsGroup, 0, len(report.Groups())),
	}
	for _, group := range report.Groups() {
		presentedGroup := tui.DiagnosticsGroup{
			ID:     group.ID(),
			Label:  group.Label(),
			Checks: make([]tui.DiagnosticsCheck, 0, len(group.Checks())),
		}
		for _, check := range group.Checks() {
			presentedGroup.Checks = append(
				presentedGroup.Checks,
				tui.DiagnosticsCheck{
					Message: check.Message(),
					Status:  check.Status(),
					Code:    check.Code(),
					Action:  check.Action(),
				},
			)
		}
		presented.Groups = append(presented.Groups, presentedGroup)
	}
	return presented, nil
}

type unavailableTUIDiagnostics struct{}

func (unavailableTUIDiagnostics) ReadDiagnostics(
	context.Context,
) (tui.DiagnosticsReport, error) {
	return tui.DiagnosticsReport{}, errTUIFactUnavailable
}

type tuiGatewayStatusSource interface {
	Probe(context.Context) (gatewayRuntimeStatus, error)
}

type tuiGatewayStatusAdapter struct {
	source tuiGatewayStatusSource
}

func (adapter tuiGatewayStatusAdapter) ReadGatewayStatus(
	ctx context.Context,
) (tui.GatewayStatus, error) {
	if adapter.source == nil || ctx == nil || ctx.Err() != nil {
		return tui.GatewayStatus{}, errTUIFactUnavailable
	}
	status, err := adapter.source.Probe(ctx)
	if err != nil || status.Validate() != nil {
		return tui.GatewayStatus{}, errTUIFactUnavailable
	}
	return tui.GatewayStatus{Status: status.Status, Serving: status.Serving}, nil
}

type unavailableTUIGatewayStatus struct{}

func (unavailableTUIGatewayStatus) ReadGatewayStatus(
	context.Context,
) (tui.GatewayStatus, error) {
	return tui.GatewayStatus{}, errTUIFactUnavailable
}

func parseHealthJSONStrict(raw []byte) (string, bool, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	t, err := dec.Token()
	if err != nil || t != json.Delim('{') {
		return "", false, errTUIFactUnavailable
	}
	fields := gatewayHealthFields{seen: make(map[string]bool)}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return "", false, errTUIFactUnavailable
		}
		key, ok := tok.(string)
		if !ok || fields.seen[key] {
			return "", false, errTUIFactUnavailable
		}
		fields.seen[key] = true
		if !fields.readField(dec, key) {
			return "", false, errTUIFactUnavailable
		}
	}
	if !finishHealthJSONObject(dec) || !fields.valid() {
		return "", false, errTUIFactUnavailable
	}
	return fields.status, fields.serving, nil
}

type gatewayHealthFields struct {
	seen          map[string]bool
	status        string
	serving       bool
	floor         uint64
	compatibility string
}

func (fields *gatewayHealthFields) readField(dec *json.Decoder, key string) bool {
	var ok bool
	switch key {
	case "status":
		fields.status, ok = readHealthString(dec)
	case "serving":
		value, err := dec.Token()
		fields.serving, ok = value.(bool)
		return err == nil && ok
	case "compatibility_revision_floor":
		value, err := dec.Token()
		n, numeric := value.(float64)
		if err != nil || !numeric || n < 0 || n != float64(uint64(n)) {
			return false
		}
		fields.floor = uint64(n)
		return true
	case "compatibility_state":
		fields.compatibility, ok = readHealthString(dec)
	case "version", "revision":
		// Binary identity does not affect runtime availability.
		_, ok = readHealthString(dec)
	default:
		return false
	}
	return ok
}

func readHealthString(dec *json.Decoder) (string, bool) {
	value, err := dec.Token()
	text, ok := value.(string)
	return text, err == nil && ok
}

func finishHealthJSONObject(dec *json.Decoder) bool {
	t, err := dec.Token()
	if err != nil || t != json.Delim('}') {
		return false
	}
	if _, err := dec.Token(); err != io.EOF {
		return false
	}
	trailing, _ := io.ReadAll(dec.Buffered())
	return len(bytes.TrimSpace(trailing)) == 0
}

func (fields gatewayHealthFields) valid() bool {
	if !fields.seen["status"] || !fields.seen["serving"] {
		return false
	}
	if fields.status != "ready" && fields.status != "degraded" {
		return false
	}
	if fields.serving != (fields.status == "ready" || fields.status == "degraded") {
		return false
	}
	hasFloor := fields.seen["compatibility_revision_floor"]
	hasCompatibility := fields.seen["compatibility_state"]
	if hasFloor != hasCompatibility {
		return false
	}
	if hasFloor && hasCompatibility {
		switch fields.compatibility {
		case "baseline", "unavailable":
			if fields.floor != 0 {
				return false
			}
		case "active", "fallback":
			if fields.floor == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

type tuiActivationAvailabilityAdapter struct {
	stateSource tuiStateRepositorySource
	httpClient  *http.Client
	address     string
}

var (
	sharedTUIActivationTransportOnce sync.Once
	sharedTUIActivationTransport     *http.Transport
)

func defaultTUIActivationTransport() *http.Transport {
	sharedTUIActivationTransportOnce.Do(func() {
		var tr *http.Transport
		if defTransport, ok := http.DefaultTransport.(*http.Transport); ok && defTransport != nil {
			tr = defTransport.Clone()
		} else {
			tr = &http.Transport{}
		}
		tr.Proxy = nil
		tr.MaxIdleConns = 4
		tr.MaxIdleConnsPerHost = 2
		tr.IdleConnTimeout = 30 * time.Second
		sharedTUIActivationTransport = tr
	})
	return sharedTUIActivationTransport
}

func disableActivationHealthRedirect(_ *http.Request, _ []*http.Request) error {
	return errors.New("redirects disabled for health check")
}

func newTUIActivationAvailabilityClient(transport http.RoundTripper) *http.Client {
	if transport == nil {
		transport = defaultTUIActivationTransport()
	} else if tr, ok := transport.(*http.Transport); ok && tr != nil {
		cloned := tr.Clone()
		cloned.Proxy = nil
		transport = cloned
	}
	return &http.Client{
		Transport:     transport,
		CheckRedirect: disableActivationHealthRedirect,
		Timeout:       2 * time.Second,
	}
}

func (adapter tuiActivationAvailabilityAdapter) ReadActivationAvailability(
	ctx context.Context,
) (tui.ActivationAvailability, error) {
	if adapter.stateSource == nil || ctx == nil || ctx.Err() != nil {
		return tui.ActivationAvailability{}, errTUIFactUnavailable
	}

	budgetCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	var gatewayServing bool

	address := adapter.address
	if address == "" {
		address = config.GatewayAddress()
	}

	client, cleanup := adapter.activationHealthClient()
	defer cleanup()

	req, err := http.NewRequestWithContext(budgetCtx, http.MethodGet, "http://"+address+gatewayStatusPath, nil)
	if err != nil {
		return tui.ActivationAvailability{}, errTUIFactUnavailable
	}

	resp, err := client.Do(req)
	if err != nil {
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return tui.ActivationAvailability{}, errTUIFactUnavailable
		}
		gatewayServing = false
	} else if resp == nil || resp.Body == nil {
		return tui.ActivationAvailability{}, errTUIFactUnavailable
	} else {
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusOK {
			return tui.ActivationAvailability{}, errTUIFactUnavailable
		}

		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxGatewayStatusResponseBytes+1))
		defer clear(raw)
		serving, parseErr := activationHealthServing(raw, readErr)
		if parseErr != nil {
			return tui.ActivationAvailability{}, errTUIFactUnavailable
		}
		gatewayServing = serving
	}

	snapshot, err := adapter.stateSource.Load(budgetCtx)
	defer snapshot.Dispose()
	if err != nil {
		return tui.ActivationAvailability{}, errTUIFactUnavailable
	}

	if err := snapshot.Validate(); err != nil {
		return tui.ActivationAvailability{}, errTUIFactUnavailable
	}

	return tui.ActivationAvailability{
		GatewayServing:  gatewayServing,
		ManagementReady: gatewayServing && activationManagementReady(snapshot),
	}, nil
}

func (adapter tuiActivationAvailabilityAdapter) activationHealthClient() (*http.Client, func()) {
	noop := func() {}
	if adapter.httpClient == nil {
		return newTUIActivationAvailabilityClient(nil), noop
	}
	c := *adapter.httpClient
	c.CheckRedirect = disableActivationHealthRedirect
	if c.Transport == nil || c.Transport == http.DefaultTransport {
		c.Transport = defaultTUIActivationTransport()
		return &c, noop
	}
	if tr, ok := c.Transport.(*http.Transport); ok && tr != nil && tr.Proxy != nil {
		cloned := tr.Clone()
		cloned.Proxy = nil
		cloned.DisableKeepAlives = true
		c.Transport = cloned
		return &c, cloned.CloseIdleConnections
	}
	return &c, noop
}

func activationHealthServing(raw []byte, readErr error) (bool, error) {
	if readErr != nil || len(raw) > maxGatewayStatusResponseBytes {
		return false, errTUIFactUnavailable
	}
	_, serving, err := parseHealthJSONStrict(raw)
	if err != nil {
		return false, errTUIFactUnavailable
	}
	return serving, nil
}

func activationManagementReady(snapshot app.StateSnapshot) bool {
	return snapshot.Revision > 0 &&
		snapshot.SchemaVersion == 2 &&
		snapshot.ManagementCredential != nil &&
		snapshot.ManagementCredential.Validate() == nil
}

type unavailableTUIActivationAvailability struct{}

func (unavailableTUIActivationAvailability) ReadActivationAvailability(
	context.Context,
) (tui.ActivationAvailability, error) {
	return tui.ActivationAvailability{}, errTUIFactUnavailable
}
