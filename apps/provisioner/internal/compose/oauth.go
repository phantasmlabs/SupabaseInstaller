package compose

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"supabase-manager/internal/contracts"
)

// Check the running Auth process, not just the rendered YAML. Never include
// inspect output or credentials in command arguments, errors or operation logs.
func (r *Runner) AuthSettingsMatch(ctx context.Context, p ProjectRef, auth contracts.AuthConfig, secrets map[string]string) (bool, error) {
	ids, err := r.executor.Run(ctx, "docker", append(r.baseArgs(p), "ps", "-q", "auth"), nil)
	if err != nil {
		return false, errors.New("cannot locate project Auth container")
	}
	fields := strings.Fields(string(ids))
	if len(fields) == 0 {
		return false, nil
	}
	if len(fields) != 1 || strings.HasPrefix(fields[0], "-") {
		return false, errors.New("ambiguous Auth container")
	}
	raw, err := r.executor.Run(ctx, "docker", []string{"inspect", "--type", "container", "--format", "{{json .Config.Env}}", fields[0]}, nil)
	defer clear(raw)
	var env []string
	if err != nil || json.Unmarshal(raw, &env) != nil || len(env) == 0 {
		return false, errors.New("cannot verify running Auth configuration")
	}
	return oauthMatches(env, auth.OAuth, secrets) && captchaMatches(env, auth.Captcha, secrets), nil
}

func oauthMatches(env []string, providers map[string]contracts.OAuthProviderConfig, secrets map[string]string) bool {
	actual := make(map[string]string)
	for _, line := range env {
		k, v, ok := strings.Cut(line, "=")
		if ok && strings.HasPrefix(k, "GOTRUE_EXTERNAL_") {
			if _, duplicate := actual[k]; duplicate {
				return false
			}
			actual[k] = v
		}
	}
	for _, name := range contracts.OAuthProviderNames {
		provider := providers[name]
		prefix := "GOTRUE_EXTERNAL_" + strings.ToUpper(name) + "_"
		enabled := actual[prefix+"ENABLED"]
		if !provider.Enabled {
			if enabled != "" && enabled != "false" {
				return false
			}
			continue
		}
		key := secrets["oauth."+name+".secret"]
		if enabled != "true" || actual[prefix+"CLIENT_ID"] != provider.ClientID || key == "" || actual[prefix+"SECRET"] != key {
			return false
		}
	}
	return true
}

func captchaMatches(env []string, c *contracts.CaptchaConfig, secrets map[string]string) bool {
	actual := map[string]string{}
	for _, line := range env {
		k, v, ok := strings.Cut(line, "=")
		if !ok || !strings.HasPrefix(k, "GOTRUE_SECURITY_CAPTCHA_") {
			continue
		}
		key := strings.TrimPrefix(k, "GOTRUE_SECURITY_CAPTCHA_")
		if _, duplicate := actual[key]; duplicate {
			return false
		}
		actual[key] = v
	}
	if c == nil || !c.Enabled {
		return (actual["ENABLED"] == "" || actual["ENABLED"] == "false") && actual["SECRET"] == ""
	}
	key := secrets["captcha.secret"]
	return actual["ENABLED"] == "true" && actual["PROVIDER"] == c.Provider && key != "" && actual["SECRET"] == key
}
