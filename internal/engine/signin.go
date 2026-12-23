package engine

import (
	"context"
	"encoding/json"
	"strings"

	"furkvpn/internal/ipc"
	"furkvpn/internal/remote"
)

// Signing in with a code sent by email: the site's API for the apps (https://<site.apiDomain>/v1/app/…,
// the same one the iPhone and Android apps use). A right code gives the key of the account with that
// email (the account is made when there was none), and the app takes it like a pasted key.
//
// What went wrong comes as one of three: "signin_refused" with the server's own words for the
// person (in Russian: a wrong code, too many letters this hour…), "signin_offline" when there was
// no answer, "signin_server" when the answer made no sense.

// siteAPIBase is where the site's API lives. Replaced in tests.
var siteAPIBase = func(site remote.SiteConfig) string { return "https://" + site.APIDomain }

// SendSignInCode has a six-digit code sent to the email.
func (e *Engine) SendSignInCode(ctx context.Context, email string) error {
	_, err := e.siteAPI(ctx, "/v1/app/auth/email", map[string]string{"email": strings.TrimSpace(email)})
	return err
}

// SignInWithCode gives the key of the account with the email, for the code from the letter.
func (e *Engine) SignInWithCode(ctx context.Context, email, code string) (string, error) {
	key, err := e.siteAPI(ctx, "/v1/app/auth/code", map[string]string{"email": strings.TrimSpace(email), "code": strings.TrimSpace(code)})
	if err != nil {
		return "", err
	}
	if key == "" {
		return "", ipc.Errorf("signin_server", "no key in the answer")
	}
	e.log.Print("signed in with a code from an email")
	return key, nil
}

// siteAPI posts to the site's API and returns the key of the answer, if it has one.
func (e *Engine) siteAPI(ctx context.Context, path string, payload any) (string, error) {
	status, body, err := e.postJSON(ctx, siteAPIBase(e.cfg().Site)+path, payload)
	if err != nil {
		return "", ipc.Errorf("signin_offline", err.Error())
	}
	// On failure: "code" for the app and "info" for the person. "error" is false or the status,
	// so it is left to the HTTP status.
	var answer struct{ Key, Info string }
	parsed := json.Unmarshal(body, &answer) == nil
	if status < 200 || status > 299 {
		if info := strings.TrimSpace(answer.Info); parsed && info != "" {
			return "", ipc.Errorf("signin_refused", info)
		}
		return "", ipc.Errorf("signin_server", "")
	}
	if !parsed {
		return "", ipc.Errorf("signin_server", "bad answer")
	}
	return strings.TrimSpace(answer.Key), nil
}
