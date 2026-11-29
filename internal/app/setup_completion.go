package app

// SetupCompletionInput carries local, network-free facts evaluated by the
// single setup-completion rule shared by CLI setup, TUI root overview, and
// TUI System -> Continue Setup.
type SetupCompletionInput struct {
	Accounts       []AccountReadinessFact
	ServiceRunning bool
	ConnectedTools int
	GenericAPIKeys int
}

// SetupCompletion is the canonical setup-completion result across all surfaces.
type SetupCompletion struct {
	AccountReady bool
	ClientReady  bool
	ServiceReady bool
	Complete     bool
}

// AccountReadyForSetup reports whether an account readiness fact counts as a
// ready account for setup completion.
func AccountReadyForSetup(fact AccountReadinessFact) bool {
	return fact.Enabled &&
		fact.Authentication == AccountAuthenticationReady &&
		fact.Setup == AccountSetupReady
}

// EvaluateSetupCompletion applies the single setup-completion rule:
// at least one ready account, a running service, and either at least one
// connected tool or at least one saved generic API key.
func EvaluateSetupCompletion(input SetupCompletionInput) SetupCompletion {
	accountReady := false
	for _, fact := range input.Accounts {
		if AccountReadyForSetup(fact) {
			accountReady = true
			break
		}
	}
	clientReady := input.ConnectedTools > 0 || input.GenericAPIKeys > 0
	serviceReady := input.ServiceRunning
	return SetupCompletion{
		AccountReady: accountReady,
		ClientReady:  clientReady,
		ServiceReady: serviceReady,
		Complete:     accountReady && clientReady && serviceReady,
	}
}
