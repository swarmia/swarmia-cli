package agent

import "testing"

func TestWrapper(t *testing.T) {
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"CLAUDE_CODE_ENTRYPOINT": "orca"}, WrapperOrca},
		{map[string]string{"ORCA_STRUCTURED_SESSION": "1"}, WrapperOrca}, // Codex in Orca
		{map[string]string{"CONDUCTOR_SESSION_ID": "s1"}, WrapperConductor},
		{map[string]string{"PASEO_AGENT_ID": "a1"}, WrapperPaseo},
		{map[string]string{"PASEO_AGENT_ID": "a1", "ORCA_STRUCTURED_SESSION": "1"}, WrapperPaseo}, // Paseo's daemon started from an Orca agent's shell
		{map[string]string{"CLAUDE_CODE_ENTRYPOINT": "cli"}, ""},
		{map[string]string{}, ""},
	} {
		if got := wrapperIn(func(k string) string { return tc.env[k] }); got != tc.want {
			t.Errorf("wrapper of %v = %q, want %q", tc.env, got, tc.want)
		}
	}
}
