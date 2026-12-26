// Package runtime wraps an OCI runtime for engines without hook directories, such as Docker.
// On `create`, it adds the lanatt hooks to the bundle when the annotation is present.
package runtime

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"lanatt/internal/wire"
)

// Target picks the OCI runtime the wrapper becomes. LANATT_RUNTIME wins; otherwise the
// name after `lanatt-` in the command name: lanatt-runc runs runc, lanatt-crun runs crun.
// Docker cannot set a runtime's environment, so per-runtime symlinks are the Docker way.
func Target(argv0, env string) (string, error) {
	t := env
	if t == "" {
		t = strings.TrimPrefix(filepath.Base(argv0), "lanatt-")
	}
	switch {
	case t == "" || t == "lanatt" || strings.HasPrefix(t, "lanatt-"):
		return "", fmt.Errorf("no target runtime in %q", argv0)
	case filepath.IsAbs(t):
		return t, nil
	case strings.ContainsRune(t, '/'):
		return "", fmt.Errorf("runtime %q must be a bare name or an absolute path", t)
	default:
		return t, nil
	}
}

// IsWrapper reports whether the command was started as a lanatt-<runtime> symlink.
func IsWrapper(argv0 string) bool {
	base := filepath.Base(argv0)
	return strings.HasPrefix(base, "lanatt-") && len(base) > len("lanatt-")
}

// Bundle returns the bundle directory of a runc `create` call, or "" for any other call.
// cwd is the bundle when --bundle is absent, as in runc.
func Bundle(args []string, cwd string) string {
	create := -1
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if i+1 < len(args) && args[i+1] == "create" {
				create = i + 1
			}
			break
		}
		if strings.HasPrefix(a, "-") {
			// runc (urfave/cli) accepts both --flag and -flag forms for long global flags.
			name, ok := strings.CutPrefix(a, "--")
			if !ok {
				name = strings.TrimPrefix(a, "-")
			}
			switch name {
			case "root", "log", "log-format", "log-level", "criu", "rootless", "cgroup-manager":
				i++
			}
			continue
		}
		if a == "create" {
			create = i
		}
		break
	}
	if create < 0 {
		return ""
	}
	rest := args[create+1:]
	bundle := ""
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		if a == "--" {
			break
		}
		switch a {
		case "--bundle", "-b":
			if i+1 < len(rest) {
				i++
				bundle = rest[i]
			}
		case "--pid-file", "--console-socket", "--preserve-fds":
			i++
		default:
			if p, ok := strings.CutPrefix(a, "--bundle="); ok && p != "" {
				bundle = p
			} else if p, ok := strings.CutPrefix(a, "-b="); ok && p != "" {
				bundle = p
			}
		}
	}
	if bundle == "" {
		return cwd
	}
	return absolute(bundle, cwd)
}

func absolute(p, cwd string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(cwd, p)
}

// InjectHooks adds createRuntime and poststop hooks to an OCI config.
// It reports false, and leaves the config alone, when the annotation is absent.
func InjectHooks(config []byte, self, socket string) ([]byte, bool, error) {
	var spec map[string]jsontext.Value
	if err := json.Unmarshal(config, &spec); err != nil {
		return nil, false, fmt.Errorf("config.json: %w", err)
	}
	var ann map[string]string
	if raw, ok := spec["annotations"]; ok {
		if err := json.Unmarshal(raw, &ann); err != nil {
			return nil, false, fmt.Errorf("config.json annotations: %w", err)
		}
	}
	if _, ok := ann[wire.AnnotationKey]; !ok {
		return config, false, nil
	}
	hooks := map[string]jsontext.Value{}
	if raw, ok := spec["hooks"]; ok {
		if err := json.Unmarshal(raw, &hooks); err != nil {
			return nil, false, fmt.Errorf("config.json hooks: %w", err)
		}
	}
	changed := false
	for _, h := range []struct{ stage, name string }{
		{"createRuntime", "create"},
		{"poststop", "stop"},
	} {
		var list []map[string]any
		if raw, ok := hooks[h.stage]; ok {
			if err := json.Unmarshal(raw, &list); err != nil {
				return nil, false, fmt.Errorf("config.json hooks.%s: %w", h.stage, err)
			}
		}
		wantArgs := []string{"lanatt", "hook", h.name, "-socket", socket}
		if hasHook(list, self, wantArgs) {
			continue
		}
		list = append(list, map[string]any{
			"path": self,
			"args": wantArgs,
		})
		b, err := json.Marshal(list, json.Deterministic(true))
		if err != nil {
			return nil, false, err
		}
		hooks[h.stage] = b
		changed = true
	}
	if !changed {
		return config, false, nil
	}
	b, err := json.Marshal(hooks, json.Deterministic(true))
	if err != nil {
		return nil, false, err
	}
	spec["hooks"] = b
	out, err := json.Marshal(spec, json.Deterministic(true))
	return out, true, err
}

func hasHook(list []map[string]any, path string, wantArgs []string) bool {
	for _, entry := range list {
		p, _ := entry["path"].(string)
		if p != path {
			continue
		}
		rawArgs, ok := entry["args"].([]any)
		if !ok || len(rawArgs) != len(wantArgs) {
			continue
		}
		args := make([]string, len(rawArgs))
		allStrings := true
		for i, v := range rawArgs {
			s, ok := v.(string)
			if !ok {
				allStrings = false
				break
			}
			args[i] = s
		}
		if allStrings && slices.Equal(args, wantArgs) {
			return true
		}
	}
	return false
}
