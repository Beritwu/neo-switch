package protocol

import (
	"os"
	"strings"
)

// SupportLevel classifies how a request constraint travels to the model.
type SupportLevel string

const (
	SupportNative      SupportLevel = "native"
	SupportEquivalent  SupportLevel = "equivalent"
	SupportApproximate SupportLevel = "approximate"
	SupportUnsupported SupportLevel = "unsupported"
)

// Capability describes one constraint on one backend path.
type Capability struct {
	Level SupportLevel `json:"level"`
	Note  string       `json:"note,omitempty"`
}

// CapabilityTable maps constraint names to backend support. Constraint names
// are stable: max_tokens, stop_sequences, sampling, structured_output,
// parallel_tool_use, search_domains.
type CapabilityTable map[string]Capability

const (
	ConstraintMaxTokens        = "max_tokens"
	ConstraintStopSequences    = "stop_sequences"
	ConstraintSampling         = "sampling"
	ConstraintStructuredOutput = "structured_output"
	ConstraintParallelToolUse  = "parallel_tool_use"
	ConstraintSearchDomains    = "search_domains"
)

// ConstraintNames returns the stable table order.
func ConstraintNames() []string {
	return []string{
		ConstraintMaxTokens,
		ConstraintStopSequences,
		ConstraintSampling,
		ConstraintStructuredOutput,
		ConstraintParallelToolUse,
		ConstraintSearchDomains,
	}
}

// Satisfied reports whether a required constraint can be honored exactly.
func (c Capability) Satisfied() bool {
	return c.Level == SupportNative || c.Level == SupportEquivalent
}

// CapabilityReporter is implemented by backends that expose their path's
// request constraint table to the server.
type CapabilityReporter interface {
	ProtocolCapabilities() CapabilityTable
}

// ParseRequiredConstraints parses X-NeoSwitch-Required-Constraints.
func ParseRequiredConstraints(raw string) map[string]bool {
	out := map[string]bool{}
	for _, token := range strings.Split(raw, ",") {
		token = strings.ToLower(strings.TrimSpace(token))
		if token == "" {
			continue
		}
		switch token {
		case "tools", "parallel_tool_disable", "parallel_tool_use":
			token = ConstraintParallelToolUse
		case "domains", "search_domain_limits":
			token = ConstraintSearchDomains
		case "sampling_params":
			token = ConstraintSampling
		case "max_output_tokens":
			token = ConstraintMaxTokens
		}
		out[token] = true
	}
	return out
}

// MissingCapabilities returns constraints that are required and not satisfied.
func MissingCapabilities(table CapabilityTable, required map[string]bool, present map[string]bool) []string {
	var missing []string
	for _, name := range ConstraintNames() {
		if !required[name] || !present[name] {
			continue
		}
		cap, ok := table[name]
		if !ok {
			missing = append(missing, name)
			continue
		}
		if !cap.Satisfied() {
			missing = append(missing, name)
		}
	}
	return missing
}

// AuxiliaryConfig constrains auxiliary calls (background/summary/safeguard/
// model-based repair) belonging to one turn. Empty AllowedPurposes means all
// purposes are allowed; non-empty Models/Fallbacks restrict choices when set.
type AuxiliaryConfig struct {
	AllowedPurposes map[string]bool
	Models          map[string]bool
	Fallbacks       map[string]bool
}

// AuxiliaryConfigFromEnv reads NEOSWITCH_AUXILIARY_PURPOSES,
// NEOSWITCH_AUXILIARY_MODELS and NEOSWITCH_AUXILIARY_FALLBACKS.
func AuxiliaryConfigFromEnv() AuxiliaryConfig {
	cfg := AuxiliaryConfig{
		AllowedPurposes: parseCSVSet(AuxiliaryEnv),
		Models:          parseCSVSet(AuxiliaryModelsEnv),
		Fallbacks:       parseCSVSet(AuxiliaryFallbacksEnv),
	}
	return cfg
}

func parseCSVSet(env string) map[string]bool {
	raw := strings.TrimSpace(os.Getenv(env))
	if raw == "" {
		return nil
	}
	set := map[string]bool{}
	for _, token := range strings.Split(raw, ",") {
		if token = strings.TrimSpace(token); token != "" {
			set[strings.ToLower(token)] = true
		}
	}
	return set
}

// AllowsPurpose reports whether a purpose may run under cfg.
func (c AuxiliaryConfig) AllowsPurpose(purpose string) bool {
	if len(c.AllowedPurposes) == 0 {
		return true
	}
	return c.AllowedPurposes[strings.ToLower(strings.TrimSpace(purpose))]
}

// AllowsModel reports whether model is allowed.
func (c AuxiliaryConfig) AllowsModel(model string) bool {
	if len(c.Models) == 0 {
		return true
	}
	return c.Models[strings.ToLower(strings.TrimSpace(model))]
}

// AllowsFallback reports whether a fallback model is allowed.
func (c AuxiliaryConfig) AllowsFallback(model string) bool {
	if len(c.Fallbacks) == 0 {
		return true
	}
	return c.Fallbacks[strings.ToLower(strings.TrimSpace(model))]
}
