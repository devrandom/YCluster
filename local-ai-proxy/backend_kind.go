package main

import "strings"

const (
	BackendKindUnknown  = "unknown"
	BackendKindVLLM     = "vllm"
	BackendKindSGLang   = "sglang"
	BackendKindExo      = "exo"
	BackendKindLlamaCPP = "llamacpp"
)

// normalizeBackendKind maps the backend families the gateway knows about
// to stable labels used in logs and Prometheus metrics. Unknown backend
// fingerprints stay "unknown" rather than being guessed.
func normalizeBackendKind(kind string) string {
	k := strings.ToLower(strings.TrimSpace(kind))
	if k == "" {
		return BackendKindUnknown
	}
	if i := strings.LastIndexByte(k, '/'); i >= 0 {
		k = k[i+1:]
	}
	switch k {
	case "vllm", "vllm-project":
		return BackendKindVLLM
	case "sglang":
		return BackendKindSGLang
	case "exo":
		return BackendKindExo
	case "llamacpp", "llama.cpp", "llama-cpp", "llama_cpp":
		return BackendKindLlamaCPP
	default:
		return BackendKindUnknown
	}
}

// backendKindFromOwners derives one backend kind from the owned_by values
// in /v1/models. Conflicting known owners are ambiguous and stay unknown.
func backendKindFromOwners(owners []string) string {
	kind := BackendKindUnknown
	for _, owner := range owners {
		k := normalizeBackendKind(owner)
		if k == BackendKindUnknown {
			continue
		}
		if kind == BackendKindUnknown {
			kind = k
			continue
		}
		if kind != k {
			return BackendKindUnknown
		}
	}
	return kind
}
