// Package config reads the reconciler's environment contract once, before any
// API access. Every input names exactly one object; nothing is a selector, a
// command or a credential.
package config

import (
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// ClaimTemplate is the only volume claim template v1 supports.
const ClaimTemplate = "data"

type Config struct {
	Namespace          string
	StatefulSetName    string
	ClaimTemplate      string
	DryRun             bool
	AllowSingleReplica bool
}

// Load validates the environment exposed by lookup (os.LookupEnv in the
// command) and reports every invalid variable at once.
func Load(lookup func(string) (string, bool)) (Config, error) {
	var cfg Config
	var errs []error

	cfg.Namespace = dnsLabel(lookup, "NAMESPACE", &errs)
	cfg.StatefulSetName = dnsLabel(lookup, "STATEFULSET_NAME", &errs)

	switch v, ok := lookup("CLAIM_TEMPLATES"); {
	case !ok || v == "":
		errs = append(errs, errors.New("CLAIM_TEMPLATES: is required"))
	case v != ClaimTemplate:
		errs = append(errs, fmt.Errorf("CLAIM_TEMPLATES: must be exactly %q in v1, got %q", ClaimTemplate, v))
	default:
		cfg.ClaimTemplate = v
	}

	cfg.DryRun = boolean(lookup, "DRY_RUN", true, &errs)
	cfg.AllowSingleReplica = boolean(lookup, "ALLOW_SINGLE_REPLICA", false, &errs)

	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return cfg, nil
}

func dnsLabel(lookup func(string) (string, bool), name string, errs *[]error) string {
	v, ok := lookup(name)
	if !ok || v == "" {
		*errs = append(*errs, fmt.Errorf("%s: is required", name))
		return ""
	}
	if problems := validation.IsDNS1123Label(v); len(problems) > 0 {
		*errs = append(*errs, fmt.Errorf("%s: %q is not a valid name: %s", name, v, strings.Join(problems, "; ")))
		return ""
	}
	return v
}

// boolean accepts only the exact lowercase words; an explicitly empty value is
// an error, not the default.
func boolean(lookup func(string) (string, bool), name string, def bool, errs *[]error) bool {
	v, ok := lookup(name)
	switch {
	case !ok:
		return def
	case v == "true":
		return true
	case v == "false":
		return false
	}
	*errs = append(*errs, fmt.Errorf("%s: must be exactly \"true\" or \"false\", got %q", name, v))
	return def
}
