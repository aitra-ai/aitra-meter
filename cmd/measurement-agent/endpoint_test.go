package main

import "testing"

// TestResolveInferenceEndpoint verifies the agent honours the
// INFERENCE_ENDPOINT environment variable, which the Helm chart sets from
// measurementAgent.inferenceProvider.config.endpoint, and that the
// --inference-endpoint flag takes precedence over it.
func TestResolveInferenceEndpoint(t *testing.T) {
	const (
		fromEnv  = "http://vllm.inference.svc:8000/metrics"
		fromFlag = "http://localhost:8080/metrics"
	)
	tests := []struct {
		name string
		env  string
		flag string
		want string
	}{
		{name: "env only", env: fromEnv, want: fromEnv},
		{name: "flag only", flag: fromFlag, want: fromFlag},
		{name: "flag overrides env", env: fromEnv, flag: fromFlag, want: fromFlag},
		{name: "neither set", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("INFERENCE_ENDPOINT", tt.env)
			if got := resolveInferenceEndpoint(tt.flag); got != tt.want {
				t.Errorf("resolveInferenceEndpoint(%q) = %q, want %q", tt.flag, got, tt.want)
			}
		})
	}
}
