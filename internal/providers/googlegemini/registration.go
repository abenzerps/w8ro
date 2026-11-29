package googlegemini

import (
	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

const (
	providerDisplayName               = "Google Gemini"
	modelCatalogSemanticRevisionValue = "model-catalog-v3"
)

func NewRegistration() (app.ProviderRegistration, error) {
	return newRegistration(nil, false)
}

func NewLifecycleRegistration(
	connector *Connector,
	executor *Executor,
) (app.ProviderRegistration, error) {
	if connector == nil || connector.validate() != nil || executor.validate() != nil {
		return app.ProviderRegistration{}, oauthError()
	}
	if _, ok := connector.refreshTransport(); !ok {
		return app.ProviderRegistration{}, oauthError()
	}
	if _, ok := connector.modelTransport(); !ok {
		return app.ProviderRegistration{}, oauthError()
	}
	if _, ok := connector.quotaTransport(); !ok {
		return app.ProviderRegistration{}, oauthError()
	}
	return newRegistrationWithExecutor(connector, executor, true)
}

func newRegistration(connector app.AccountConnector, lifecycle bool) (app.ProviderRegistration, error) {
	return newRegistrationWithExecutor(connector, nil, lifecycle)
}

func newRegistrationWithExecutor(
	connector app.AccountConnector,
	executor app.Executor,
	lifecycle bool,
) (app.ProviderRegistration, error) {
	descriptor, err := LifecycleDescriptor()
	if err != nil {
		return app.ProviderRegistration{}, err
	}
	if !lifecycle {
		for index := range descriptor.AccountKinds {
			descriptor.AccountKinds[index].Capabilities = []app.ProviderCapability{}
		}
	}
	semanticRevision, err := app.ParseModelCatalogSemanticRevision(modelCatalogSemanticRevisionValue)
	if err != nil {
		return app.ProviderRegistration{}, credentialError()
	}
	var refresher app.CredentialRefresher
	var modelSource app.ModelSource
	var quotaReader app.QuotaReader
	if lifecycle {
		var ok bool
		refresher, ok = connector.(app.CredentialRefresher)
		if !ok || refresher == nil {
			return app.ProviderRegistration{}, oauthError()
		}
		modelSource, ok = connector.(app.ModelSource)
		if !ok || modelSource == nil {
			return app.ProviderRegistration{}, oauthError()
		}
		quotaReader, ok = connector.(app.QuotaReader)
		if !ok || quotaReader == nil {
			return app.ProviderRegistration{}, oauthError()
		}
	}
	return app.ProviderRegistration{
		ProviderID:                   descriptor.ProviderID,
		Descriptor:                   descriptor,
		CredentialCodec:              NewCredentialCodec(),
		AccountConnector:             connector,
		CredentialRefresher:          refresher,
		ModelSource:                  modelSource,
		ModelCatalogSemanticRevision: semanticRevision,
		Executor:                     executor,
		QuotaReader:                  quotaReader,
	}, nil
}

// LifecycleDescriptor declares implemented lifecycle support independently of
// profile availability. Runtime registries still use NewRegistration or the
// fully assembled NewLifecycleRegistration, never this declaration alone.
func LifecycleDescriptor() (app.ProviderDescriptor, error) {
	providerID, err := accounts.ParseProviderID(providerIDValue)
	if err != nil {
		return app.ProviderDescriptor{}, credentialError()
	}
	personal, err := accounts.ParseAccountKind(personalKind)
	if err != nil {
		return app.ProviderDescriptor{}, credentialError()
	}
	info, err := personalConnectionInfo()
	if err != nil {
		return app.ProviderDescriptor{}, err
	}
	return app.ProviderDescriptor{
		ProviderID: providerID, DisplayName: providerDisplayName,
		AccountKinds: []app.ProviderKindDescriptor{{Kind: personal, ConnectionInfo: info, Capabilities: []app.ProviderCapability{
			app.ProviderCapabilityAdd,
			app.ProviderCapabilityReauthenticate,
			app.ProviderCapabilityRefresh,
			app.ProviderCapabilityModelDiscovery,
			app.ProviderCapabilityExecution,
			app.ProviderCapabilityQuota,
		}}},
	}, nil
}
