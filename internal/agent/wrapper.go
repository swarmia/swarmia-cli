package agent

import "os"

// Values of events.Record.AgentWrapper.
const (
	WrapperOrca      = "orca"      // orca.dev
	WrapperConductor = "conductor" // conductor.build
	WrapperPaseo     = "paseo"     // paseo.sh
	WrapperHerdr     = "herdr"     // herdr.dev
)

// detector is an app an agent can run in, and how its environment shows it.
// The agent vendor's own apps (Claude Desktop, IDE extensions) are not wrappers.
type detector struct {
	name string
	// entrypoint is the CLAUDE_CODE_ENTRYPOINT it sets, if any.
	entrypoint string
	// envs are variables it sets. Any one is enough.
	envs []string
}

// detectors lists the detected wrappers. The first match wins.
// All variables are inherited, so a wrapper started from inside another sees both.
// Only a wrapper started from a shell can be the inner one, so those come first.
var detectors = []detector{
	// Set for every agent its daemon launches. The daemon can start from a shell.
	// It clears CLAUDE_CODE_ENTRYPOINT.
	{name: WrapperPaseo, envs: []string{"PASEO_AGENT_ID"}},
	// HERDR_PANE_ID: set for every process in a herdr pane.
	// HC_TERMINAL_ID: set for every terminal of herdr-core, which the desktop app runs on.
	{name: WrapperHerdr, envs: []string{"HERDR_PANE_ID", "HC_TERMINAL_ID"}},
	// Desktop apps start from the OS, not from a shell, so they come last.
	// CONDUCTOR_SESSION_ID: set for every agent it launches.
	{name: WrapperConductor, envs: []string{"CONDUCTOR_SESSION_ID"}},
	// Codex has no entrypoint: ORCA_STRUCTURED_SESSION covers it.
	{name: WrapperOrca, entrypoint: "orca", envs: []string{"ORCA_STRUCTURED_SESSION"}},
}

// entrypointEnv says how Claude Code was launched, e.g. "cli" or "orca".
// It is inherited like any other variable.
const entrypointEnv = "CLAUDE_CODE_ENTRYPOINT"

// Wrapper is the app the agent runs in.
// It is "" when none is detected.
func Wrapper() string { return wrapperIn(os.Getenv) }

// wrapperIn is Wrapper, reading the environment with getenv.
func wrapperIn(getenv func(string) string) string {
	entrypoint := getenv(entrypointEnv)
	for _, d := range detectors {
		if d.entrypoint != "" && d.entrypoint == entrypoint {
			return d.name
		}
		for _, e := range d.envs {
			if getenv(e) != "" {
				return d.name
			}
		}
	}
	return ""
}

// WrapperEnv lists the variables Wrapper reads.
func WrapperEnv() []string {
	env := []string{entrypointEnv}
	for _, d := range detectors {
		env = append(env, d.envs...)
	}
	return env
}
