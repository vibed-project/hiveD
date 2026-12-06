package drone

// The environment the Scheduler gives every Cell. The names are repeated here
// so that the Drone does not link the Scheduler and what it pulls in; a test
// checks that they match.
const (
	EnvKeeperURL      = "HIVED_KEEPER_URL"
	EnvBootstrapToken = "HIVED_BOOTSTRAP_TOKEN" //nolint:gosec // a variable name, not a credential
	EnvColony         = "HIVED_COLONY"
	EnvRun            = "HIVED_RUN"
	EnvAttempt        = "HIVED_ATTEMPT"
)
