package agent

import "testing"

func TestWrapper(t *testing.T) {
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"CLAUDE_CODE_ENTRYPOINT": "orca"}, WrapperOrca},
		{map[string]string{"ORCA_STRUCTURED_SESSION": "1"}, WrapperOrca},
		{map[string]string{"CONDUCTOR_SESSION_ID": "s1"}, WrapperConductor},
		{map[string]string{"PASEO_AGENT_ID": "a1"}, WrapperPaseo},
		{map[string]string{"PASEO_AGENT_ID": "a1", "ORCA_STRUCTURED_SESSION": "1"}, WrapperOrca}, // Paseo started from an Orca agent: misread
		{map[string]string{"HERDR_PANE_ID": "p1"}, WrapperHerdr},
		{map[string]string{"HERDR_PANE_ID": "p1", "CLAUDE_CODE_ENTRYPOINT": "orca"}, WrapperOrca},  // Orca in a herdr pane
		{map[string]string{"HERDR_PANE_ID": "p1", "ORCA_STRUCTURED_SESSION": "1"}, WrapperOrca},    // Orca Codex in a herdr pane
		{map[string]string{"HERDR_PANE_ID": "p1", "CONDUCTOR_SESSION_ID": "s1"}, WrapperConductor}, // Conductor in a herdr pane
		{map[string]string{"HERDR_PANE_ID": "p1", "PASEO_AGENT_ID": "a1"}, WrapperPaseo},           // Paseo in a herdr pane
		{map[string]string{"CLAUDE_CODE_ENTRYPOINT": "cli"}, ""},
		{map[string]string{}, ""},
	} {
		if got := wrapperIn(func(k string) string { return tc.env[k] }); got != tc.want {
			t.Errorf("wrapper of %v = %q, want %q", tc.env, got, tc.want)
		}
	}
}
