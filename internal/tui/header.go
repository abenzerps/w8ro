package tui

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const headerFactTimeout = 2 * time.Second

type AvailabilityReader interface {
	AvailableAccountCount(context.Context) (int, error)
}

type ServiceStatusReader interface {
	ReadServiceStatus(context.Context) (ServiceStatus, error)
}

type ServiceStatus uint8

const (
	ServiceStatusRunning ServiceStatus = iota + 1
	ServiceStatusInstalledNotRunning
	ServiceStatusInstalledNotLoaded
	ServiceStatusNotInstalled
)

// UpdateNoticeReader reports the release version announced by the last known
// good product channel. It reads local state only.
type UpdateNoticeReader interface {
	ReadUpdateNotice(context.Context) (version string, available bool)
}

type ClipboardWriter func(context.Context, string) error

type HeaderDependencies struct {
	Version                   string
	APIBaseURL                string
	Service                   ServiceStatusReader
	ServiceActions            ServiceActionExecutor
	Availability              AvailabilityReader
	Quota                     QuotaReader
	Models                    ModelsReader
	BulkActions               BulkActionExecutor
	Platforms                 PlatformsReader
	PlatformActions           PlatformActionExecutor
	Accounts                  AccountsReader
	AccountActions            AccountActionExecutor
	AccountSetup              AccountSetupCoordinator
	RootOverview              RootOverviewReader
	SetupReadiness            SetupReadinessReader
	Diagnostics               DiagnosticsReader
	Gateway                   GatewayStatusReader
	ClipboardWriter           ClipboardWriter
	ClipboardNoFallbackNotice string
	UpdateNotice              UpdateNoticeReader
	About                     AboutFacts
	APIKeys                   APIKeysReader
	APIKeyActions             APIKeysActions
	ActivationAvailability    ActivationAvailabilityReader
}

func (dependencies HeaderDependencies) valid() bool {
	return validHeaderVersion(dependencies.Version) &&
		validHeaderAPIBaseURL(dependencies.APIBaseURL) &&
		!nilInterface(dependencies.Service) &&
		!nilInterface(dependencies.ServiceActions) &&
		!nilInterface(dependencies.Availability) &&
		!nilInterface(dependencies.Quota) &&
		!nilInterface(dependencies.Models) &&
		!nilInterface(dependencies.BulkActions) &&
		!nilInterface(dependencies.Platforms) &&
		!nilInterface(dependencies.PlatformActions) &&
		!nilInterface(dependencies.Accounts) &&
		!nilInterface(dependencies.AccountActions) &&
		!nilInterface(dependencies.AccountSetup) &&
		!nilInterface(dependencies.SetupReadiness) &&
		!nilInterface(dependencies.RootOverview) &&
		!nilInterface(dependencies.Diagnostics) &&
		!nilInterface(dependencies.Gateway) &&
		dependencies.ClipboardWriter != nil &&
		dependencies.About.valid() &&
		!nilInterface(dependencies.APIKeys) &&
		!nilInterface(dependencies.APIKeyActions) &&
		!nilInterface(dependencies.ActivationAvailability)
}

func validHeaderVersion(value string) bool {
	if value == "" || !utf8.ValidString(value) || strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return false
		}
	}
	return true
}

func validHeaderAPIBaseURL(value string) bool {
	if value == "" || !utf8.ValidString(value) || strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if unicode.IsControl(character) || unicode.IsSpace(character) {
			return false
		}
	}
	return true
}

func nilInterface(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map,
		reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func validServiceStatus(status ServiceStatus) bool {
	switch status {
	case ServiceStatusRunning,
		ServiceStatusInstalledNotRunning,
		ServiceStatusInstalledNotLoaded,
		ServiceStatusNotInstalled:
		return true
	default:
		return false
	}
}

type factState uint8

const (
	factLoading factState = iota
	factReady
	factUnknown
)

type serviceFact struct {
	state  factState
	status ServiceStatus
}

type availabilityFact struct {
	state factState
	count int
}

type updateNoticeFact struct {
	state   factState
	version string
}

type serviceFactMessage struct {
	request uint64
	status  ServiceStatus
	ok      bool
}

type availabilityFactMessage struct {
	request uint64
	count   int
	ok      bool
}

type updateNoticeFactMessage struct {
	version string
}

type headerPresentation struct {
	productName   string
	version       string
	identity      string
	apiLabel      string
	apiURL        string
	apiEndpoint   string
	serviceLabel  string
	serviceKind   semanticStatus
	serviceText   string
	routingLabel  string
	routingText   string
	notice        string
	noticeFirst   string
	noticeSecond  string
	noticeCompact string
}

func presentHeader(
	header HeaderDependencies,
	service serviceFact,
	availability availabilityFact,
	notice updateNoticeFact,
) headerPresentation {
	serviceKind, serviceText := serviceFactPresentation(service)
	presentation := headerPresentation{
		productName:  productName,
		version:      header.Version,
		identity:     productName + " " + header.Version,
		apiLabel:     apiHeaderLabel,
		apiURL:       header.APIBaseURL,
		apiEndpoint:  apiHeaderLabel + " " + header.APIBaseURL,
		serviceLabel: "Service",
		serviceKind:  serviceKind,
		serviceText:  serviceText,
		routingLabel: "Routing",
		routingText:  availabilityFactPresentation(availability),
	}
	if notice.state == factReady && validUpdateNoticeVersion(notice.version) {
		presentation.notice = "Update available: " +
			notice.version + " - run 'w8ro update'"
		presentation.noticeFirst = "Update available: " + notice.version
		presentation.noticeSecond = "Run 'w8ro update'"
		presentation.noticeCompact = "Update " + notice.version + ": run 'w8ro update'"
	}
	return presentation
}

func (presentation headerPresentation) layoutInput() headerLayoutInput {
	spacing := shellSpacing()
	serviceLabelWidth := lipgloss.Width(presentation.serviceLabel)
	routingLabelWidth := lipgloss.Width(presentation.routingLabel)
	serviceValueWidth := lipgloss.Width(
		statusIndicatorFilled + " " + presentation.serviceText,
	)
	return headerLayoutInput{
		IdentityWidth: lipgloss.Width(presentation.identity),
		LeftWidth: max(
			lipgloss.Width(presentation.identity),
			lipgloss.Width(presentation.apiEndpoint),
		),
		Rows: [gridHeaderContentHeight]headerGridRowInput{
			{
				RightWidth: serviceLabelWidth +
					spacing.headerLabelGap +
					serviceValueWidth,
				LabelWidth: serviceLabelWidth,
			},
			{
				RightWidth: routingLabelWidth +
					spacing.headerLabelGap +
					lipgloss.Width(presentation.routingText),
				LabelWidth: routingLabelWidth,
			},
		},
		LabelWidth: max(serviceLabelWidth, routingLabelWidth),
		Notice: headerNoticeInput{
			Width:        lipgloss.Width(presentation.notice),
			FirstWidth:   lipgloss.Width(presentation.noticeFirst),
			SecondWidth:  lipgloss.Width(presentation.noticeSecond),
			CompactWidth: lipgloss.Width(presentation.noticeCompact),
		},
	}
}

func loadServiceFact(
	reader ServiceStatusReader,
	timeout time.Duration,
) tea.Cmd {
	return loadServiceFactWithRequest(reader, 0, timeout)
}

func loadServiceFactWithRequest(
	reader ServiceStatusReader,
	request uint64,
	timeout time.Duration,
) tea.Cmd {
	return func() tea.Msg {
		if nilInterface(reader) || timeout <= 0 {
			return serviceFactMessage{request: request}
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		status, err := reader.ReadServiceStatus(ctx)
		return serviceFactMessage{
			request: request,
			status:  status,
			ok:      err == nil && validServiceStatus(status),
		}
	}
}

func loadAvailabilityFact(
	reader AvailabilityReader,
	request uint64,
	timeout time.Duration,
) tea.Cmd {
	return func() tea.Msg {
		if nilInterface(reader) || timeout <= 0 {
			return availabilityFactMessage{request: request}
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		count, err := reader.AvailableAccountCount(ctx)
		return availabilityFactMessage{
			request: request,
			count:   count,
			ok:      err == nil && count >= 0,
		}
	}
}

const maxUpdateNoticeVersionLength = 28

// validUpdateNoticeVersion keeps the notice free of layout-unsafe text and
// bounded so that its first line always fits the supported header width.
func validUpdateNoticeVersion(value string) bool {
	if len(value) == 0 || len(value) > maxUpdateNoticeVersionLength ||
		!utf8.ValidString(value) {
		return false
	}
	for index := 0; index < len(value); index++ {
		if value[index] < 0x21 || value[index] > 0x7e {
			return false
		}
	}
	return true
}

func loadUpdateNotice(
	reader UpdateNoticeReader,
	timeout time.Duration,
) tea.Cmd {
	return func() tea.Msg {
		if nilInterface(reader) || timeout <= 0 {
			return updateNoticeFactMessage{}
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		version, available := reader.ReadUpdateNotice(ctx)
		if !available || !validUpdateNoticeVersion(version) {
			return updateNoticeFactMessage{}
		}
		return updateNoticeFactMessage{version: version}
	}
}

func serviceFactPresentation(fact serviceFact) (semanticStatus, string) {
	switch fact.state {
	case factReady:
		switch fact.status {
		case ServiceStatusRunning:
			return statusSuccess, "Running"
		case ServiceStatusInstalledNotRunning:
			return statusWarning, "Installed · Not running"
		case ServiceStatusInstalledNotLoaded:
			return statusWarning, "Installed · Not loaded"
		case ServiceStatusNotInstalled:
			return statusIdle, "Not installed"
		}
	case factUnknown:
		return statusError, "Unknown"
	}
	return statusLoading, "Loading"
}

func availabilityFactPresentation(fact availabilityFact) string {
	switch fact.state {
	case factReady:
		noun := "accounts"
		if fact.count == 1 {
			noun = "account"
		}
		return "Automatic · " + strconv.Itoa(fact.count) + " " + noun + " available"
	case factUnknown:
		return "Automatic · Availability unknown"
	default:
		return "Automatic · Loading availability"
	}
}

func (current model) updateServiceFact(message serviceFactMessage) (tea.Model, tea.Cmd) {
	if message.request != 0 && message.request != current.serviceFactRequest {
		return current, nil
	}
	current.service = serviceFact{state: factUnknown}
	current.serviceFrame = 0
	if message.ok {
		current.service = serviceFact{
			state:  factReady,
			status: message.status,
		}
	}
	if current.screen == screenService &&
		current.serviceFlow == serviceFlowApplying &&
		current.serviceRefreshPending {
		current.serviceFlow = serviceFlowResult
		current.serviceRefreshPending = false
		current.contextOffset = 0
	}
	current.recalculateLayout(current.layout.Width, current.layout.Height)
	current = current.normalized()
	return current, nil
}

func (current model) updateServiceLoadingTick(message serviceLoadingTickMessage) (tea.Model, tea.Cmd) {
	if current.service.state != factLoading {
		return current, nil
	}
	current.serviceFrame = (current.serviceFrame + 1) % 2
	return current, current.serviceLoadingTick()
}

func (current model) reloadAvailability() (model, tea.Cmd) {
	current.availabilityRequest++
	return current, loadAvailabilityFact(current.header.Availability, current.availabilityRequest, headerFactTimeout)
}

func (current model) updateAvailabilityFact(message availabilityFactMessage) (tea.Model, tea.Cmd) {
	if message.request != current.availabilityRequest {
		return current, nil
	}
	current.availability = availabilityFact{state: factUnknown}
	if message.ok {
		current.availability = availabilityFact{
			state: factReady,
			count: message.count,
		}
	}
	current.recalculateLayout(current.layout.Width, current.layout.Height)
	current = current.normalized()
	return current, nil
}

func (current model) updateUpdateNoticeFact(message updateNoticeFactMessage) (tea.Model, tea.Cmd) {
	current.notice = updateNoticeFact{state: factUnknown}
	if message.version != "" {
		current.notice = updateNoticeFact{
			state:   factReady,
			version: message.version,
		}
	}
	current.recalculateLayout(current.layout.Width, current.layout.Height)
	current = current.normalized()
	return current, nil
}
