//go:build e2e

package controlplane

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/e2e/entire"
	"github.com/mxschmitt/playwright-go"
)

// deviceLogin runs `entire login --device` against production and completes
// the approval in a headless browser: GitHub on Entire's provider picker,
// GitHub sign-in as the test user with its password and authenticator code,
// then the Authorize button on Entire's device page. The login runs in dir, outside any repository checkout. The
// returned error never carries the password, the TOTP secret, the device
// code, or the approval URL. GitHub consent pages the login answered are
// summarized, redacted the same way, into login-consent.txt under runDir.
func deviceLogin(ctx context.Context, dir, runDir, username, password, totpSecret string) error {
	cmd := execx.NonInteractive(ctx, entire.BinPath(), "login", "--device")
	cmd.Dir = dir
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start entire login: %w", err)
	}

	type result struct {
		output string
		err    error
	}
	done := make(chan result, 1)
	exited := make(chan struct{})
	reader := bufio.NewReader(stdoutPipe)

	code, approvalURL, err := readDevicePrompt(reader)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return fmt.Errorf("%w\nstderr:\n%s", err, stderr.String())
	}
	redact := credentialRedactor{
		exact: strings.NewReplacer(code, "[device code]", approvalURL, "[approval url]", password, "[password]", totpSecret, "[totp secret]"),
		// GitHub shows a login in its own capitalization, which can differ
		// from the secret's.
		username: regexp.MustCompile("(?i)" + regexp.QuoteMeta(username)),
	}

	go func() {
		// Drain before Wait: Wait closes the pipe.
		rest, _ := io.ReadAll(reader)
		done <- result{output: string(rest), err: cmd.Wait()}
		close(exited)
	}()

	consent, approveErr := approveInBrowser(ctx, exited, approvalURL, code, username, password, totpSecret)
	if len(consent) > 0 {
		// Best effort: the summary is evidence for CI, not part of the login.
		_ = os.WriteFile(filepath.Join(runDir, "login-consent.txt"), []byte(redact.Replace(strings.Join(consent, "\n\n"))+"\n"), 0o644)
	}
	if approveErr != nil {
		_ = cmd.Process.Kill()
	}
	res := <-done
	if approveErr != nil {
		return fmt.Errorf("browser approval: %s", redact.Replace(approveErr.Error()))
	}
	if res.err != nil {
		return fmt.Errorf("entire login: %w\n%s", res.err, redact.Replace(res.output+stderr.String()))
	}
	// The success mark shares its physical line with "Waiting for approval… ",
	// and reads "Login complete (signed in at <core>)." when the login server
	// dispatched to a regional core.
	if !strings.Contains(res.output, "✓ Login complete") {
		return fmt.Errorf("entire login exited 0 without reporting completion:\n%s", redact.Replace(res.output+stderr.String()))
	}
	fmt.Println("control-plane e2e: logged in")
	return nil
}

// credentialRedactor removes the login's secrets from text bound for CI
// logs and artifacts.
type credentialRedactor struct {
	exact    *strings.Replacer
	username *regexp.Regexp
}

func (r credentialRedactor) Replace(s string) string {
	return r.username.ReplaceAllLiteralString(r.exact.Replace(s), "[username]")
}

// readDevicePrompt reads the device code and the approval URL from the login
// output. The CLI prints "Device code: <code>", then "Login URL:" followed by
// the URL on the next line.
func readDevicePrompt(stdout *bufio.Reader) (code, approvalURL string, err error) {
	wantURL := false
	for {
		line, err := stdout.ReadString('\n')
		if err != nil {
			return "", "", fmt.Errorf("entire login ended before printing the device prompt: %w", err)
		}
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "Device code: "):
			code = strings.TrimPrefix(line, "Device code: ")
		case line == "Login URL:":
			wantURL = true
		case wantURL && line != "":
			approvalURL = line
			wantURL = false
		}
		if code != "" && approvalURL != "" {
			return code, approvalURL, nil
		}
	}
}

// approveInBrowser drives the approval page until the login process exits. It
// returns an unredacted summary of each GitHub consent page it answered.
func approveInBrowser(ctx context.Context, exited <-chan struct{}, approvalURL, code, username, password, totpSecret string) ([]string, error) {
	pw, err := playwright.Run()
	if err != nil {
		return nil, fmt.Errorf("start playwright (install it with `go run github.com/mxschmitt/playwright-go/cmd/playwright install chromium`): %w", err)
	}
	defer func() { _ = pw.Stop() }()
	browser, err := pw.Chromium.Launch(playwright.BrowserTypeLaunchOptions{Headless: playwright.Bool(true)})
	if err != nil {
		return nil, fmt.Errorf("launch chromium: %w", err)
	}
	defer func() { _ = browser.Close() }()
	page, err := browser.NewPage()
	if err != nil {
		return nil, fmt.Errorf("open page: %w", err)
	}
	page.SetDefaultTimeout(10_000)
	if _, err := page.Goto(approvalURL, playwright.PageGotoOptions{WaitUntil: playwright.WaitUntilStateDomcontentloaded}); err != nil {
		return nil, fmt.Errorf("open approval page: %w", err)
	}

	a := &approver{page: page, code: code, username: username, password: password, totpSecret: totpSecret}
	if err := driveApproval(ctx, exited, a); err != nil {
		// The page is the only evidence of why the flow stopped (a GitHub
		// interstitial, a disabled button); the caller redacts the summary.
		return a.consent, fmt.Errorf("%w\n%s", err, describePage(page))
	}
	return a.consent, nil
}

// driveApproval steps through the login pages until the login process exits.
func driveApproval(ctx context.Context, exited <-chan struct{}, a *approver) error {
	tick := time.NewTicker(750 * time.Millisecond)
	defer tick.Stop()
	// A page the stepper cannot advance (a sign-in form shown again, an
	// authenticator prompt that reloaded without an error) is reported by
	// name instead of surfacing as the context deadline.
	const stallAfter = time.Minute
	lastURL, lastChange := "", time.Now()
	for {
		select {
		case <-exited:
			return nil
		case <-ctx.Done():
			return fmt.Errorf("login did not complete: %w", ctx.Err())
		case <-tick.C:
		}
		if u := a.page.URL(); u != lastURL {
			lastURL, lastChange = u, time.Now()
		} else if time.Since(lastChange) > stallAfter {
			return fmt.Errorf("login stalled on %s for %s", pageName(u), stallAfter)
		}
		if err := a.step(); err != nil {
			return err
		}
	}
}

// pageName is a page URL without its query, which on the device page carries
// the code. A host-less URL such as about:blank is named by scheme and opaque
// part instead of the raw string, which could carry parameters.
func pageName(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "an unparseable page"
	}
	if u.Host == "" && u.Path == "" {
		return u.Scheme + ":" + u.Opaque
	}
	return u.Host + u.Path
}

// approver takes one action per step on whichever page the login flow is
// showing; the caller waits between steps for redirects to settle.
type approver struct {
	page                           playwright.Page
	code                           string
	username, password, totpSecret string
	submitted, otpSubmitted        bool
	chosenProvider, visitedGitHub  bool
	// consent summarizes each GitHub OAuth page answered, unredacted.
	consent []string
}

var (
	gitHubBadCredentials = regexp.MustCompile(`(?i)incorrect username or password`)
	gitHubVerification   = regexp.MustCompile(`(?i)verify your identity|enter.*(authentication|verification) code|captcha`)
	gitHubVerifyPaths    = regexp.MustCompile(`/sessions/verified-device|/sudo`)
	gitHubOTPRejected    = regexp.MustCompile(`(?i)two-factor authentication failed`)
	gitHubSignIn         = regexp.MustCompile(`(?i)^sign in$`)
	gitHubVerify         = regexp.MustCompile(`(?i)^verify$`)
	gitHubAuthenticator  = regexp.MustCompile(`(?i)authenticator app`)
	gitHubAuthorizeApp   = regexp.MustCompile(`(?i)^(re)?authorize\b`)
	entireContinueGitHub = regexp.MustCompile(`(?i)^continue with github$`)
	entireOAuthApp       = regexp.MustCompile(`(?i)\bentire\b`)
)

func (a *approver) step() error {
	current, err := url.Parse(a.page.URL())
	if err != nil {
		return fmt.Errorf("page url: %w", err)
	}
	var stepErr error
	switch {
	case current.String() == "about:blank":
		return nil
	case current.Scheme == "https" && current.Host == "github.com":
		a.visitedGitHub = true
		stepErr = a.stepGitHub(current)
	case isEntireURL(current):
		stepErr = a.stepEntire()
	default:
		return fmt.Errorf("login redirected outside GitHub or Entire: %s", current.Host)
	}
	// A redirect can replace the document between inspecting and acting on it;
	// the next tick sees the new page.
	if stepErr != nil && isContextDestroyed(stepErr) {
		return nil
	}
	return stepErr
}

func (a *approver) stepGitHub(current *url.URL) error {
	body, err := a.page.Locator("body").InnerText()
	if err != nil {
		return err
	}
	if gitHubBadCredentials.MatchString(body) {
		return errors.New("GitHub rejected the username or password")
	}
	if strings.HasPrefix(current.Path, "/sessions/two-factor") {
		return a.stepTwoFactor(body)
	}
	if gitHubVerifyPaths.MatchString(current.Path) || gitHubVerification.MatchString(body) {
		return errors.New("GitHub requires additional verification; username/password cannot complete this login")
	}

	login := a.page.Locator(`input[name="login"]`)
	if visible, _ := login.IsVisible(); visible && !a.submitted {
		if err := login.Fill(a.username); err != nil {
			return err
		}
		if err := a.page.Locator(`input[name="password"]`).Fill(a.password); err != nil {
			return err
		}
		a.submitted = true
		return a.page.GetByRole(*playwright.AriaRoleButton, playwright.PageGetByRoleOptions{Name: gitHubSignIn}).Click()
	}
	// OAuth consent for the Entire app: the first-time grant, and GitHub's
	// reauthorization, which busy CI hours trigger. A consent form submits
	// the grant with its name="authorize" value="1" button, whose label names
	// the app's owner rather than the app. Only the OAuth page is answered.
	if current.Path != "/login/oauth/authorize" {
		return nil
	}
	// Grant only Entire's app: a flow sent to another OAuth app stalls and
	// reports the page instead of handing it the test user's account.
	if !a.grantsToEntire(current, body) {
		return nil
	}
	authorize := a.page.Locator(`form button[name="authorize"][value="1"]`).
		Or(a.page.GetByRole(*playwright.AriaRoleButton, playwright.PageGetByRoleOptions{Name: gitHubAuthorizeApp})).First()
	if visible, _ := authorize.IsVisible(); !visible {
		return nil
	}
	if enabled, _ := authorize.IsEnabled(); !enabled {
		a.engage(authorize)
		return nil
	}
	a.consent = append(a.consent, describePage(a.page))
	return authorize.Click()
}

// engage makes the page look focused and in use: GitHub keeps the OAuth
// Authorize button disabled against clickjacking, and a headless page never
// earns it on its own. The next step clicks the button once it is enabled.
// Best effort: a button that never enables is left to the stall check, which
// describes the page.
func (a *approver) engage(button playwright.Locator) {
	_ = a.page.BringToFront()
	_ = button.Hover(playwright.LocatorHoverOptions{Force: playwright.Bool(true), Timeout: playwright.Float(1000)})
}

// grantsToEntire reports whether the OAuth page on current hands its grant to
// Entire. The redirect_uri decides when the request carries one: the grant
// goes where it points, whatever the page says. Without it, the page must name
// Entire as a word apart from the signed-in login, which the page also shows
// and which could itself contain the word.
func (a *approver) grantsToEntire(current *url.URL, body string) bool {
	if raw := current.Query().Get("redirect_uri"); raw != "" {
		redirect, err := url.Parse(raw)
		return err == nil && isEntireURL(redirect)
	}
	withoutLogin := regexp.MustCompile("(?i)"+regexp.QuoteMeta(a.username)).ReplaceAllLiteralString(body, " ")
	return entireOAuthApp.MatchString(withoutLogin)
}

// isEntireURL reports an https URL on entire.io or one of its subdomains.
func isEntireURL(u *url.URL) bool {
	host := u.Hostname()
	return u.Scheme == "https" && (host == "entire.io" || strings.HasSuffix(host, ".entire.io"))
}

// stepTwoFactor answers GitHub's authenticator-app prompt with the current
// TOTP code. GitHub auto-submits a complete code, so the Verify button is
// only clicked when it is still there.
func (a *approver) stepTwoFactor(body string) error {
	if gitHubOTPRejected.MatchString(body) {
		return errors.New("GitHub rejected the one-time code; check the TOTP secret and the clock")
	}
	otp := a.page.Locator(`input[name="app_otp"], input[autocomplete="one-time-code"]`).First()
	if visible, _ := otp.IsVisible(); !visible {
		// GitHub offered another second factor first; switch to the app.
		app := a.page.GetByRole(*playwright.AriaRoleLink, playwright.PageGetByRoleOptions{Name: gitHubAuthenticator}).
			Or(a.page.GetByRole(*playwright.AriaRoleButton, playwright.PageGetByRoleOptions{Name: gitHubAuthenticator})).First()
		if visible, _ := app.IsVisible(); visible {
			return app.Click()
		}
		return nil
	}
	if a.otpSubmitted {
		return nil
	}
	code, err := totpCode(a.totpSecret, time.Now())
	if err != nil {
		return err
	}
	if err := otp.Fill(code); err != nil {
		return err
	}
	a.otpSubmitted = true
	verify := a.page.GetByRole(*playwright.AriaRoleButton, playwright.PageGetByRoleOptions{Name: gitHubVerify})
	if visible, _ := verify.IsVisible(); visible {
		if enabled, _ := verify.IsEnabled(); enabled {
			return verify.Click()
		}
	}
	return nil
}

func (a *approver) stepEntire() error {
	// A fresh browser first lands on the sign-in page, which offers GitHub and
	// Google. The test user is a GitHub account, so pick GitHub once.
	//
	// The click only starts the redirect, so the picker can still be showing
	// on the next tick; until the browser has reached GitHub, keep waiting and
	// leave a redirect that never happens to the stall check (the URL does not
	// move). The picker and the device page share /cli/auth, so the URL cannot
	// tell them apart. Seeing the picker after GitHub means the sign-in did not
	// take, and clicking again would loop without tripping the stall check.
	continueGitHub := a.page.GetByRole(*playwright.AriaRoleLink, playwright.PageGetByRoleOptions{Name: entireContinueGitHub}).First()
	if visible, _ := continueGitHub.IsVisible(); visible {
		switch {
		case !a.chosenProvider:
			a.chosenProvider = true
			return continueGitHub.Click()
		case a.visitedGitHub:
			return errors.New("entire's sign-in page came back after the GitHub sign-in")
		default:
			return nil
		}
	}
	// The device page comes back from GitHub with the code prefilled; fill it
	// only when the inputs are visibly empty.
	part1 := a.page.GetByLabel("Code part 1")
	if visible, _ := part1.IsVisible(); visible {
		if value, _ := part1.InputValue(); value == "" {
			left, right, _ := strings.Cut(a.code, "-")
			if err := part1.Fill(left); err != nil {
				return err
			}
			if err := a.page.GetByLabel("Code part 2").Fill(right); err != nil {
				return err
			}
		}
	}
	authorize := a.page.GetByRole(*playwright.AriaRoleButton, playwright.PageGetByRoleOptions{Name: "Authorize", Exact: playwright.Bool(true)})
	if visible, _ := authorize.IsVisible(); visible {
		if enabled, _ := authorize.IsEnabled(); enabled {
			return authorize.Click()
		}
	}
	return nil
}

// describePageJS summarizes the visible page: its title, headings, and
// buttons (marking disabled ones). Free page text and input values are never
// read; GitHub pages can show the account's display name or email.
const describePageJS = `() => {
  const visible = (el) => !!(el.offsetWidth || el.offsetHeight || el.getClientRects().length);
  const clean = (s) => (s || "").replace(/\s+/g, " ").trim();
  const lines = ["title: " + clean(document.title)];
  for (const h of document.querySelectorAll("h1, h2, h3")) {
    if (visible(h)) lines.push("heading: " + clean(h.innerText).slice(0, 120));
  }
  for (const b of document.querySelectorAll("button, input[type=submit], [role=button]")) {
    if (!visible(b)) continue;
    const label = clean(b.innerText || b.value || b.getAttribute("aria-label"));
    lines.push("button: " + label.slice(0, 80) + (b.disabled ? " (disabled)" : ""));
  }
  return lines.join("\n");
}`

// describePage names the page the login stopped on and summarizes what it
// shows, for the failure message. The caller redacts it before printing.
func describePage(page playwright.Page) string {
	name := pageName(page.URL())
	// Where an OAuth page sends its grant decides whether the stepper answers
	// it; only the host is shown, as the rest can carry state.
	if u, err := url.Parse(page.URL()); err == nil {
		if raw := u.Query().Get("redirect_uri"); raw != "" {
			if redirect, err := url.Parse(raw); err == nil {
				name += " (redirect_uri host " + redirect.Hostname() + ")"
			}
		}
	}
	summary, err := page.Evaluate(describePageJS)
	if err != nil {
		return fmt.Sprintf("page %s (summary unavailable: %v)", name, err)
	}
	text, _ := summary.(string)
	return fmt.Sprintf("page %s:\n%s", name, text)
}

func isContextDestroyed(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "Execution context was destroyed") || strings.Contains(msg, "Cannot find context")
}
