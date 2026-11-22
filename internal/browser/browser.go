// Package browser resolves media URLs by driving a managed Chromium instance
// and recording the requests a site's own player makes.
//
// Media is resolved only from network traffic: the package never reads,
// rewrites or evaluates site JavaScript, so it does not depend on minified
// identifiers or bundle layout. Callers describe which requests they want with
// a predicate and may opt into clicking explicitly selected source/play buttons.
// They receive the observed requests together with the headers Chromium
// actually sent, which is the minimum context needed to replay the media
// outside the browser.
//
// # Preparing the profile
//
// Origins commonly gate their watch routes behind an interactive bot check
// that no automated browser can pass. The clearance is a cookie, so it only
// has to be earned once per profile:
//
//	chromium --user-data-dir="$XDG_STATE_HOME/tarragon/anime/browser" \
//	    https://mkissa.to/anime/<showId>/p-1-sub
//
// Tick the check and wait for the player. Captures then run headless in the
// same profile. With AutoClearance enabled, Capture opens the visible window
// automatically and retries once after clearance. Otherwise it returns manual
// instructions. A check that needs more time returns ErrClearancePending while
// the window remains open; complete it and retry playback.
//
// An origin can also serve the page normally and put the check in front of the
// player, for example when its API refuses the session until a human ticks a
// box. Such a page never requests media, so a capture that saw a challenge
// frame and nothing playable reports ErrChallenged rather than ErrNoMedia.
//
// # Known limitations
//
//   - Resolution costs a real page load. Measured against mkissa.to: about
//     2.9s cold, including Chromium start-up, and about 2.9s warm, of which
//     2s is the deliberate settle window. Next-episode prefetch and the
//     provider's stream cache are what keep this off the critical path.
//   - The clearance cookie is bound to the profile, the user agent and, in
//     practice, the client's address. Copying the profile to another machine
//     or network does not carry it over. The user agent follows the installed
//     browser's version for the same reason: a version pinned in the source
//     stops matching the moment the browser is upgraded past it, and the
//     clearance the visible window earns is then refused to the capture.
//   - By default, only the source the page loads by itself is captured.
//     Providers may opt into at most three source-button retries with
//     Request.FallbackSelector and one play-button attempt per source with
//     Request.PlayButtonPath, within the existing capture deadline. Other
//     player, embed, ad and challenge interactions remain out of scope.
//   - Captured URLs carry signed, expiring tokens. They are cached briefly
//     and must be re-resolved rather than persisted.
//   - Media that a page only ever exposes as a blob: URL cannot be handed to
//     an external player at all; such requests are rejected rather than
//     returned as an unusable answer.
//   - An origin that streams adaptive tracks without ever requesting a
//     manifest is out of reach for the same reason. Every quality is its own
//     file, the audio is separate files again, and nothing on the wire names
//     which is which, so a capture can see the tracks but cannot tell a
//     1.6 Mbps video from a 50 kbps one or from the audio. Callers are
//     expected to refuse such a source rather than pick from it; a wrong pick
//     plays silently or at the worst quality and looks like a broken player.
//   - Chromium is required. Without it stream resolution is unavailable and
//     callers must degrade to another provider.
package browser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"tarragon-anime/internal/streamlog"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
)

var (
	// ErrUnavailable reports that no usable Chromium build was found.
	ErrUnavailable = errors.New("no Chromium binary found")
	// ErrChallenged reports that the origin answered the page request with a
	// bot check instead of the page, or that the page put an interactive check
	// in front of its player. The clearance cookie lives in the persistent
	// profile, so a human has to pass the check once.
	ErrChallenged = errors.New("origin served a bot challenge")
	// ErrNoMedia reports that the page loaded but made no matching request.
	ErrNoMedia = errors.New("no media request observed")
	// ErrClickFailed distinguishes a failed source/play interaction from silence.
	ErrClickFailed = errors.New("browser button interaction failed")
	// ErrClosed reports use of a resolver that has been shut down.
	ErrClosed = errors.New("browser resolver is closed")
	// ErrProfileLocked reports that another process already holds the browser
	// profile. Chromium refuses to share a user data directory, and the
	// clearance cookie lives in that directory, so profiles cannot simply be
	// duplicated per process.
	ErrProfileLocked = errors.New("browser profile is already in use by another process")
)

// UserAgent is the user agent presented to the site when the installed
// browser's version cannot be read. A capture must send one: headless
// Chromium otherwise advertises itself as headless and is challenged on sight.
const UserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + userAgentFallbackMajor + ".0.0.0 Safari/537.36"

const userAgentFallbackMajor = "153"

// userAgentTemplate is Chromium's own reduced desktop user agent. Everything
// but the major version has been frozen upstream since the user agent
// reduction, so the major version is the only part worth deriving.
const userAgentTemplate = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s.0.0.0 Safari/537.36"

var (
	userAgentOnce  sync.Map // binary path -> user agent
	chromeMajorRe  = regexp.MustCompile(`(\d+)\.\d+\.\d+\.\d+`)
	versionTimeout = 5 * time.Second
)

// userAgentFor builds the user agent from the installed browser's own version.
//
// The clearance cookie is bound to the user agent, and the origin cross-checks
// that user agent against the client hints Chromium derives from the real
// build. A pinned version therefore stops working the moment the browser is
// upgraded past it: the visible window earns a clearance under the real
// version, and the headless capture is challenged again presenting the stale
// one, which fails playback with no visible cause.
func userAgentFor(bin string) string {
	if cached, ok := userAgentOnce.Load(bin); ok {
		return cached.(string)
	}
	agent := fmt.Sprintf(userAgentTemplate, chromeMajor(bin))
	userAgentOnce.Store(bin, agent)
	return agent
}

func chromeMajor(bin string) string {
	ctx, cancel := context.WithTimeout(context.Background(), versionTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	if err != nil {
		return userAgentFallbackMajor
	}
	match := chromeMajorRe.FindSubmatch(out)
	if match == nil {
		return userAgentFallbackMajor
	}
	return string(match[1])
}

// windowSize must describe a desktop-sized viewport: players are commonly
// mounted lazily when they scroll into view, and a small headless window
// leaves them unmounted so no media request is ever made.
const windowSize = "1920,1080"

// Candidate is a single request observed while the page was open.
type Candidate struct {
	// Source is the capture-local ordinal, never a URL or a site's button text.
	Source string
	// URL is the fully qualified request URL.
	URL string
	// Kind is the Chromium resource type, for example "Media" or "XHR".
	Kind string
	// MIME is the response content type, empty until the response arrives.
	MIME string
	// Status is the response status, zero until the response arrives.
	Status int
	// Headers are the request headers Chromium sent, verbatim.
	Headers map[string]string
	// Frame identifies the frame that issued the request, so requests from
	// the player frame can be told apart from the host page.
	Frame string
	// Bytes is how much of the response body has arrived so far. Split-track
	// sources fetch a small initialisation segment for every quality they
	// might pick before committing to one, and those probes are
	// indistinguishable from the real track by URL alone; only the volume
	// that follows tells them apart.
	Bytes int64
	// Observed is the delay from navigation or the latest source/play retry to the request.
	Observed time.Duration
}

// SourceID restricts source provenance to identifiers assigned by the collector.
// Resolver implementations must not turn arbitrary upstream labels into log data.
func SourceID(source string) string {
	switch source {
	case "source-1", "source-2", "source-3":
		return source
	default:
		return "default"
	}
}

// Outcome classifies browser failures without exposing CDP errors or URLs.
func Outcome(ctx context.Context, err error) (string, string) {
	status, reason := streamlog.Outcome(ctx, err)
	if status != "failed" {
		return status, reason
	}
	switch {
	case errors.Is(err, ErrClickFailed):
		return "failed", "button_interaction_failed"
	case errors.Is(err, ErrChallenged), errors.Is(err, ErrClearancePending):
		return "unavailable", "clearance_required"
	case errors.Is(err, ErrNoMedia):
		return "unavailable", "no_matching_media"
	}
	return status, reason
}

// Request describes one capture.
type Request struct {
	// PageURL is the site page to open.
	PageURL string
	// Accept reports whether an observed request is wanted. It is called
	// from the event loop and must not block.
	Accept func(Candidate) bool
	// Ready optionally selects which accepted candidates start and keep the
	// settle window. Nil treats every accepted candidate as ready. Like Accept,
	// it runs in the event loop and must not block.
	Ready func(Candidate) bool
	// Settle is how long to keep observing after the first ready request
	// so alternates, such as higher quality variants or subtitle tracks, are
	// not missed. The window resets when no ready candidates remain.
	// Non-positive values use the resolver's default settle window.
	Settle time.Duration
	// FallbackSelector optionally identifies safe top-level source buttons by
	// CSS selector. After the no-media grace period, capture clicks the next
	// visible, enabled button with an untried nonempty text label, including
	// the active source if it matches. At most three labels are tried within
	// the existing deadline. Empty disables all source-button interaction.
	FallbackSelector string
	// PlayButtonPath optionally locates a safe play button: the last CSS
	// selector matches buttons, and each preceding selector must uniquely
	// match a visible iframe (at most three frames). The final frame must
	// contain exactly one HTML video, paused. After no-media grace, capture
	// tries play once per source before switching sources, within the same
	// deadline. Empty disables play-button interaction; no site player APIs
	// are called and no other frames are searched.
	PlayButtonPath []string
}

// Options configure a Resolver. The zero value is usable; see New.
type Options struct {
	// Binary is the Chromium executable. Empty discovers one on PATH.
	Binary string
	// ProfileDir is a persistent user data directory. It holds the clearance
	// cookie for the origin's bot check and must not be shared with the
	// user's own browser profile.
	ProfileDir string
	// Headless runs Chromium without a visible window.
	Headless bool
	// Timeout bounds a single capture attempt, covering queueing, startup,
	// navigation, source/play-button fallbacks and settle. A bot check does not
	// spend it; the retry after clearance is given a fresh budget.
	Timeout time.Duration
	// IdleTimeout shuts the browser down after this long without work.
	IdleTimeout time.Duration
	// MaxSessions bounds concurrent captures.
	MaxSessions int
	// AutoClearance opens a visible browser window when the origin serves a
	// bot check, so the clearance can be earned without a terminal. Without a
	// display, the caller receives ErrNoDisplay and manual instructions.
	AutoClearance bool
	// ClearanceWait is how long a capture waits inline for the check to
	// clear. Origins commonly clear themselves within seconds, which keeps
	// playback going without anyone touching the window.
	ClearanceWait time.Duration
	// ClearanceTimeout is how long the window stays open waiting for a human
	// before it is closed again.
	ClearanceTimeout time.Duration
	// Logger receives lifecycle messages.
	Logger *log.Logger
}

const (
	defaultTimeout     = 45 * time.Second
	defaultIdleTimeout = 2 * time.Minute
	defaultMaxSessions = 2
	defaultSettle      = 1500 * time.Millisecond
	// noMediaGrace is how long after the load event a page is given to start
	// requesting media before giving up or trying an explicit source/play button.
	// A player that autoplays has asked well inside this; waiting the whole
	// capture budget only delays the same answer.
	noMediaGrace            = 12 * time.Second
	maxSourceAttempts       = 3
	maxPlayFrames           = 3
	defaultClearanceWait    = 20 * time.Second
	defaultClearanceTimeout = 5 * time.Minute
)

// engine abstracts the browser process so the resolver's lifecycle can be
// exercised without Chromium.
type engine interface {
	capture(context.Context, Request) ([]Candidate, error)
	close()
}

// Resolver owns a lazily started Chromium process and hands out bounded,
// cancellable capture sessions on it.
type Resolver struct {
	opts         Options
	sem          chan struct{}
	newEngine    func(context.Context, Options) (engine, error)
	newClearance func(context.Context, Options, string) (clearance, error)

	// Serialize process transitions so a new Chromium never races a shutdown
	// for ownership of the persistent profile.
	process chan struct{}

	mu          sync.Mutex
	clearing    *clearanceSession
	eng         engine
	active      int
	idle        *time.Timer
	closed      bool
	starting    chan struct{}
	startCancel context.CancelFunc
	done        chan struct{}
}

// New returns a resolver. Chromium is not started until the first capture, so
// constructing a resolver on a machine without a browser is harmless.
func New(opts Options) *Resolver {
	if opts.Timeout <= 0 {
		opts.Timeout = defaultTimeout
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = defaultIdleTimeout
	}
	if opts.MaxSessions <= 0 {
		opts.MaxSessions = defaultMaxSessions
	}
	if opts.ClearanceWait <= 0 {
		opts.ClearanceWait = defaultClearanceWait
	}
	if opts.ClearanceTimeout <= 0 {
		opts.ClearanceTimeout = defaultClearanceTimeout
	}
	if opts.Logger == nil {
		opts.Logger = log.New(io.Discard, "", 0)
	}
	return &Resolver{
		opts:         opts,
		sem:          make(chan struct{}, opts.MaxSessions),
		process:      make(chan struct{}, 1),
		newEngine:    newChromeEngine,
		newClearance: newChromeClearance,
		done:         make(chan struct{}),
	}
}

// Capture opens the page and returns the requests Accept matched, in the order
// they were observed. It returns ErrNoMedia when the page loaded but nothing
// matched, and ErrChallenged when the origin served a bot check instead.
func (r *Resolver) Capture(ctx context.Context, req Request) ([]Candidate, error) {
	if req.PageURL == "" {
		return nil, errors.New("browser capture: page URL is required")
	}
	if req.Accept == nil {
		return nil, errors.New("browser capture: accept predicate is required")
	}
	if req.Settle <= 0 {
		req.Settle = defaultSettle
	}

	found, err := r.captureAttempt(ctx, req)
	if !errors.Is(err, ErrChallenged) && !errors.Is(err, ErrClearancePending) {
		return found, err
	}
	// The clearance cannot be earned headlessly, so put a window on the check.
	// Origins commonly clear themselves within seconds, which turns this into
	// a short pause instead of a failed playback.
	if clearErr := r.clear(ctx, req.PageURL, !errors.Is(err, ErrClearancePending)); clearErr != nil {
		return nil, clearErr
	}
	r.opts.Logger.Printf("bot check cleared, resolving again")
	found, err = r.captureAttempt(ctx, req)
	if errors.Is(err, ErrChallenged) {
		// A check that passed in the window but not here means the clearance
		// did not transfer, which is a configuration fault rather than a
		// challenge the user can pass by trying again. Say so.
		err = r.challengeError(req.PageURL)
		r.opts.Logger.Print("browser challenged again after clearance reason=clearance_required")
		return nil, err
	}
	return found, err
}

// captureAttempt bounds one page load by Timeout. The budget is per attempt on
// purpose: the bot check between attempts is paced by a human, and charging it
// to the capture leaves the retry too little time to start Chromium and load
// the page, which fails the playback silently right after the check passed.
func (r *Resolver) captureAttempt(ctx context.Context, req Request) ([]Candidate, error) {
	ctx, cancel := context.WithTimeout(ctx, r.opts.Timeout)
	defer cancel()

	finish := streamlog.Start(ctx, "browser", "capture")
	found, err := r.captureOnce(ctx, req)
	finish(Outcome(ctx, err))
	// A capture that fails on a deadline or a dropped page is otherwise
	// invisible: the provider folds it into a fallback message and the
	// challenge path in particular leaves the log ending at "browser started".
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrChallenged) {
		status, reason := Outcome(ctx, err)
		r.opts.Logger.Printf("browser capture status=%s reason=%s", status, reason)
	}
	return found, err
}

func (r *Resolver) captureOnce(ctx context.Context, req Request) ([]Candidate, error) {
	// A visible bot-check window owns the profile directory, which Chromium
	// refuses to share, so there is nothing to capture with until it closes.
	if r.clearancePending() {
		return nil, ErrClearancePending
	}

	select {
	case r.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-r.done:
		return nil, ErrClosed
	}
	defer func() { <-r.sem }()

	eng, err := r.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer r.release()

	found, err := eng.capture(ctx, req)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil && isEngineFailure(err) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		// The browser itself is unusable; drop it so the next capture starts
		// a fresh process instead of reusing a dead connection.
		r.opts.Logger.Print("browser session failed, restarting Chromium reason=engine_failure")
		r.discard(eng)
	}
	return found, err
}

// challengeError explains how to clear the origin's bot check. The clearance
// is a cookie in the persistent profile and cannot be earned headlessly, so
// the message has to name the profile and the exact command that earns it;
// otherwise the failure reaches the launcher with no way to act on it.
func (r *Resolver) challengeError(pageURL string) error {
	profile := r.opts.ProfileDir
	if profile == "" {
		if dir, err := DefaultProfileDir(); err == nil {
			profile = dir
		}
	}
	if profile == "" {
		return ErrChallenged
	}
	bin := r.opts.Binary
	if bin == "" {
		bin = "chromium"
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	return fmt.Errorf("%w: stop the anime plugin to release its browser profile, pass the check with %s --user-data-dir=%s %s, then close Chromium, restart the plugin and retry",
		ErrChallenged, quote(bin), quote(profile), quote(pageURL))
}

// Close shuts the browser down. It is safe to call more than once.
func (r *Resolver) Close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	close(r.done)
	if r.startCancel != nil {
		r.startCancel()
	}
	if r.idle != nil {
		r.idle.Stop()
		r.idle = nil
	}
	session := r.clearing
	if session != nil {
		session.cancel()
		r.mu.Unlock()
		<-session.done
		r.mu.Lock()
	}
	eng := r.eng
	r.eng = nil
	r.mu.Unlock()

	if eng != nil {
		r.process <- struct{}{}
		eng.close()
		<-r.process
	}
}

func (r *Resolver) acquire(ctx context.Context) (engine, error) {
	for {
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return nil, ErrClosed
		}
		if r.clearing != nil {
			r.mu.Unlock()
			return nil, ErrClearancePending
		}
		if err := ctx.Err(); err != nil {
			r.mu.Unlock()
			return nil, err
		}
		if r.eng != nil {
			if r.idle != nil {
				r.idle.Stop()
				r.idle = nil
			}
			r.active++
			eng := r.eng
			r.mu.Unlock()
			return eng, nil
		}
		starting := r.starting
		var result chan error
		if starting == nil {
			starting = make(chan struct{})
			r.starting = starting
			startCtx, cancel := context.WithCancel(ctx)
			r.startCancel = cancel
			result = make(chan error, 1)
			go func() {
				r.process <- struct{}{}
				defer func() { <-r.process }()
				eng, err := r.newEngine(startCtx, r.opts)
				r.mu.Lock()
				if err == nil {
					err = startCtx.Err()
				}
				if r.closed {
					err = ErrClosed
				} else if r.clearing != nil {
					err = ErrClearancePending
				}
				if err == nil {
					r.eng = eng
					r.idle = time.AfterFunc(r.opts.IdleTimeout, r.shutdownIdle)
				}
				r.mu.Unlock()
				if err != nil && eng != nil {
					eng.close()
				}
				cancel()
				r.mu.Lock()
				r.starting, r.startCancel = nil, nil
				result <- err
				close(starting)
				r.mu.Unlock()
			}()
		}
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-r.done:
			return nil, ErrClosed
		case <-starting:
			if result != nil {
				if err := <-result; err != nil {
					return nil, err
				}
			}
		}
	}
}

func (r *Resolver) release() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active--
	if r.active > 0 || r.closed || r.eng == nil {
		return
	}
	r.idle = time.AfterFunc(r.opts.IdleTimeout, r.shutdownIdle)
}

func (r *Resolver) shutdownIdle() {
	r.process <- struct{}{}
	defer func() { <-r.process }()
	r.mu.Lock()
	if r.active > 0 || r.closed || r.eng == nil {
		r.mu.Unlock()
		return
	}
	eng := r.eng
	r.eng, r.idle = nil, nil
	r.mu.Unlock()

	r.opts.Logger.Printf("browser idle, stopping Chromium")
	eng.close()
}

// discard drops eng only if it is still the current engine, so a slow failing
// session cannot tear down a browser a later session already replaced.
func (r *Resolver) discard(eng engine) {
	r.process <- struct{}{}
	defer func() { <-r.process }()
	r.mu.Lock()
	if r.eng != eng {
		r.mu.Unlock()
		return
	}
	r.eng = nil
	r.mu.Unlock()
	eng.close()
}

// engineFailure marks errors that mean the browser process is unusable, as
// opposed to a page that simply produced nothing.
type engineFailure struct{ err error }

func (e engineFailure) Error() string { return e.err.Error() }
func (e engineFailure) Unwrap() error { return e.err }

func isEngineFailure(err error) bool {
	var failure engineFailure
	return errors.As(err, &failure)
}

// isProfileLocked recognises Chromium's refusal to open a user data directory
// that another instance already owns. It reports the condition through the
// launch output because the launcher surfaces it only as text.
func isProfileLocked(err error) bool {
	message := err.Error()
	return strings.Contains(message, "ProcessSingleton") || strings.Contains(message, "SingletonLock")
}

// FindBinary locates a Chromium-family browser on PATH.
func FindBinary() (string, error) {
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "chrome"} {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", ErrUnavailable
}

// DefaultProfileDir is the persistent profile the resolver uses when the
// configuration does not name one. It is kept out of the user's own browser
// data so site logins and cookies are never shared with it.
func DefaultProfileDir() (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "tarragon", "anime", "browser"), nil
}

type chromeEngine struct {
	launcher *launcher.Launcher
	browser  *rod.Browser
	cdp      proto.Client
	cancel   context.CancelFunc
	logger   *log.Logger
	// Channels remain shared when the engine is copied for per-capture logging.
	interactions chan struct{}
}

func newChromeEngine(ctx context.Context, opts Options) (engine, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	bin := opts.Binary
	if bin == "" {
		found, err := FindBinary()
		if err != nil {
			return nil, err
		}
		bin = found
	}
	profile := opts.ProfileDir
	if profile == "" {
		dir, err := DefaultProfileDir()
		if err != nil {
			return nil, err
		}
		profile = dir
	}
	if err := os.MkdirAll(profile, 0o700); err != nil {
		return nil, fmt.Errorf("prepare browser profile: %w", err)
	}

	l := launcher.New().
		Context(ctx).
		Bin(bin).
		UserDataDir(profile).
		Set("no-first-run").
		Set("no-default-browser-check").
		Set("disable-background-networking").
		Set("disable-sync").
		Set("mute-audio").
		Set("autoplay-policy", "no-user-gesture-required").
		Set("window-size", windowSize).
		// Must match what the visible clearance window sends, or the cookie it
		// earned is rejected here and the capture is challenged all over again.
		Set("user-agent", userAgentFor(bin)).
		// Replace Rod's default feature list, which disables site isolation.
		Set("disable-features", "Translate").
		Delete("disable-site-isolation-trials").
		// Origins behind a bot check refuse browsers that advertise
		// automation, which would make every capture fail the challenge.
		Delete("enable-automation").
		Set("disable-blink-features", "AutomationControlled")
	if opts.Headless {
		l = l.HeadlessNew(true)
	} else {
		l = l.Headless(false)
	}

	controlURL, err := l.Launch()
	if err != nil {
		if isProfileLocked(err) {
			return nil, fmt.Errorf("%w: %s", ErrProfileLocked, profile)
		}
		return nil, fmt.Errorf("launch Chromium: %w", err)
	}

	// Startup cancellation must not become the shared connection's lifetime.
	lifetime, cancel := context.WithCancel(context.Background())
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	client, err := cdp.StartWithURL(lifetime, controlURL, nil)
	b := rod.New().Context(lifetime).NoDefaultDevice()
	if err == nil {
		err = b.Client(client).Connect()
	}
	if err != nil {
		cancel()
		l.Kill()
		return nil, fmt.Errorf("connect to Chromium: %w", err)
	}
	if !stop() || ctx.Err() != nil {
		cancel()
		l.Kill()
		return nil, ctx.Err()
	}
	opts.Logger.Printf("browser started bin=%s profile=%s headless=%t", bin, profile, opts.Headless)
	return &chromeEngine{launcher: l, browser: b, cdp: client, cancel: cancel, logger: opts.Logger, interactions: make(chan struct{}, 1)}, nil
}

// Wait for clean exit before releasing profile ownership so Chromium can flush
// its cookie store. Kill is a backstop, not the normal shutdown path.
func (e *chromeEngine) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	defer e.cancel()
	_ = e.browser.Context(ctx).Close()
	pid := e.launcher.PID()
	for pid > 0 && ctx.Err() == nil {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	// launcher.Cleanup would delete the persistent profile.
	e.launcher.Kill()
	// Kill sends a signal but does not wait for Chromium to release its lock.
	deadline := time.Now().Add(2 * time.Second)
	for pid > 0 && time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (e *chromeEngine) capture(ctx context.Context, req Request) (found []Candidate, err error) {
	source := "default"
	finish := streamlog.Start(ctx, source, "browser_source")
	defer func() {
		if ctx.Err() != nil {
			found, err = nil, ctx.Err()
		}
		finish(Outcome(ctx, err))
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A new navigation must not steal focus from another capture's trusted click.
	target, err := (proto.TargetCreateTarget{URL: "about:blank", Background: true}).Call(e.browser.Context(ctx))
	if err != nil {
		return nil, engineFailure{fmt.Errorf("open browser page: %w", err)}
	}
	defer func() {
		// Page.Close uses the cancelled page context and may wait for unload handlers.
		cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = (proto.TargetCloseTarget{TargetID: target.TargetID}).Call(e.browser.Context(cleanup))
	}()
	page, err := e.browser.Context(ctx).PageFromTarget(target.TargetID)
	if err != nil {
		return nil, engineFailure{fmt.Errorf("attach browser page: %w", err)}
	}

	if err := observerCall(ctx, e.cdp, page.SessionID, proto.NetworkEnable{}); err != nil {
		return nil, engineFailure{fmt.Errorf("observe browser network: %w", err)}
	}
	// The load event is what makes "the player never asked for media"
	// distinguishable from "the page is still loading".
	if err := observerCall(ctx, e.cdp, page.SessionID, proto.PageEnable{}); err != nil {
		return nil, engineFailure{fmt.Errorf("observe browser page: %w", err)}
	}

	col := newCollector(req)
	col.rootFrame = page.FrameID
	observeCtx, stop := context.WithCancel(ctx)
	defer stop()
	observeErr := make(chan error, 1)
	go observeNetwork(observeCtx, e.cdp, page.SessionID, e.browser.Context(observeCtx).Event(), col, observeErr)
	if err := observerCall(ctx, e.cdp, page.SessionID, attachFrames); err != nil {
		return nil, engineFailure{fmt.Errorf("observe isolated frames: %w", err)}
	}

	if err := page.Navigate(req.PageURL); err != nil {
		return nil, fmt.Errorf("open %s: %w", req.PageURL, err)
	}

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	tried := map[string]bool{}
	playAttempted := false
	foregrounded := false
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case err := <-observeErr:
			return nil, err
		case <-ticker.C:
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if col.challenged() {
				return nil, ErrChallenged
			}
			if found, done := col.settled(); done {
				if len(found) == 0 {
					return nil, fmt.Errorf("%w: %s", ErrNoMedia, col.observed())
				}
				return found, nil
			}
			if !foregrounded {
				// Default autoplay may depend on visibility. Promote this new page
				// once input is free, without blocking its navigation or network work.
				select {
				case e.interactions <- struct{}{}:
					if ctx.Err() != nil {
						<-e.interactions
						return nil, ctx.Err()
					}
					err := (proto.PageBringToFront{}).Call(page)
					<-e.interactions
					if err != nil {
						return nil, fmt.Errorf("activate browser page: %w", err)
					}
					foregrounded = true
				default:
				}
			}
			if col.exhausted() {
				var playButton *playerButton
				var sourceButton *rod.Element
				var label string
				var err error
				if !playAttempted {
					playButton, err = findPlayButton(page, req.PlayButtonPath)
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if !col.exhausted() || col.challenged() {
					continue
				}
				play := playButton != nil
				if err == nil && !play {
					sourceButton, label, err = nextSourceButton(page, req.FallbackSelector, tried)
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if !col.exhausted() || col.challenged() {
						continue
					}
				}
				if err == nil && (play || sourceButton != nil) {
					err = e.withInteraction(ctx, page, col, func() error {
						foregrounded = true
						// The selected frame/button or paused state may have changed
						// while another page owned foreground input. Revalidate in full.
						if play {
							playButton, err = findPlayButton(page, req.PlayButtonPath)
						} else {
							sourceButton, label, err = nextSourceButton(page, req.FallbackSelector, tried)
						}
						if err != nil {
							return err
						}
						if ctx.Err() != nil {
							return ctx.Err()
						}
						if (playButton == nil && sourceButton == nil) || !col.exhausted() || col.challenged() {
							return nil
						}
						// Reset before Click: its handler may request media immediately.
						nextSource := source
						if !play {
							nextSource = fmt.Sprintf("source-%d", len(tried)+1)
						}
						if !col.resetForSource(nextSource) {
							return nil
						}
						if !play {
							finish("unavailable", "no_matching_media")
							source = nextSource
							finish = streamlog.Start(ctx, source, "browser_source")
						}
						playAttempted = play
						var finishPlay func(string, string)
						if play {
							finishPlay = streamlog.Start(ctx, source, "browser_play")
							if e.logger != nil {
								e.logger.Print("browser player start")
							}
						} else {
							tried[label] = true
							if e.logger != nil {
								e.logger.Printf("browser source fallback attempt=%d", len(tried))
							}
						}
						if play {
							err = playButton.click(page)
						} else {
							err = sourceButton.Click(proto.InputMouseButtonLeft, 1)
						}
						if finishPlay != nil {
							if err == nil && ctx.Err() == nil {
								finishPlay("resolved", "click_dispatched")
							} else {
								finishPlay(Outcome(ctx, errors.Join(ErrClickFailed, err)))
							}
						}
						return err
					})
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if err == nil {
						continue
					}
				}
				// Rod errors can contain DOM text; keep failure diagnostics data-free.
				if err != nil {
					return nil, errors.Join(ErrNoMedia, ErrClickFailed)
				}
				err = col.noMediaError()
				if errors.Is(err, ErrChallenged) && e.logger != nil {
					e.logger.Print("browser page is waiting on a bot check reason=clearance_required")
				}
				return nil, err
			}
		}
	}
}

// Foreground changes and input share a gate; navigation and network observation
// remain parallel, even while a covered button holds that gate.
func (e *chromeEngine) withInteraction(ctx context.Context, root *rod.Page, col *collector, click func() error) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			// Late media/challenges must not wait behind another page's click.
			if !col.exhausted() || col.challenged() {
				return nil
			}
		case e.interactions <- struct{}{}:
			defer func() { <-e.interactions }()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !col.exhausted() || col.challenged() {
				return nil
			}
			// Use the ROOT session and the capture context, not the button's iframe
			// or rod.Page.Activate (which uses the shared browser's lifetime).
			if err := (proto.PageBringToFront{}).Call(root.Context(ctx)); err != nil {
				return err
			}
			return click()
		}
	}
}

func findPlayButton(page *rod.Page, path []string) (*playerButton, error) {
	if len(path) == 0 || len(path) > maxPlayFrames+1 {
		return nil, nil
	}
	for _, selector := range path {
		if strings.TrimSpace(selector) == "" {
			return nil, nil
		}
	}
	var framesToPlayer []frameBoundary
	targetRoot := page
	for _, selector := range path[:len(path)-1] {
		frames, err := page.Elements(selector)
		if err != nil || len(frames) != 1 {
			return nil, err
		}
		iframe, err := frames[0].Matches("iframe")
		if err != nil || !iframe {
			return nil, err
		}
		visible, err := frames[0].Visible()
		if err != nil || !visible {
			return nil, err
		}
		frame, err := frames[0].Frame()
		if err != nil {
			return nil, err
		}
		page, err = isolatedFramePage(frame)
		if err != nil {
			return nil, err
		}
		boundary := frameBoundary{owner: frames[0]}
		if page != frame {
			boundary.parent = targetRoot
			boundary.child = page
			targetRoot = page
		}
		framesToPlayer = append(framesToPlayer, boundary)
	}
	videos, err := page.Elements("video")
	if err != nil || len(videos) != 1 {
		return nil, err
	}
	buttons, err := page.Elements(path[len(path)-1])
	if err != nil {
		return nil, err
	}
	for _, button := range buttons {
		if err := page.GetContext().Err(); err != nil {
			return nil, err
		}
		enabled, err := button.Matches(`button:enabled:not([aria-disabled="true"])`)
		if err != nil || !enabled {
			continue
		}
		visible, err := button.Visible()
		if err != nil || !visible {
			continue
		}
		// Read only standard DOM state, never a site's player functions. Check
		// last so a video that started during button lookup is not toggled.
		paused, err := videos[0].Eval(`() => this instanceof HTMLVideoElement && this.paused`)
		if err != nil {
			return nil, err
		}
		if !paused.Value.Bool() {
			return nil, nil
		}
		return &playerButton{Element: button, video: videos[0], frames: framesToPlayer}, nil
	}
	return nil, page.GetContext().Err()
}

// nextSourceButton considers only provider-selected top-level buttons, in DOM
// order. The caller records the label before clicking, including failed clicks.
func nextSourceButton(page *rod.Page, selector string, tried map[string]bool) (*rod.Element, string, error) {
	if selector == "" || len(tried) >= maxSourceAttempts {
		return nil, "", nil
	}
	buttons, err := page.Elements(selector)
	if err != nil {
		return nil, "", err
	}
	for _, button := range buttons {
		if err := page.GetContext().Err(); err != nil {
			return nil, "", err
		}
		enabled, err := button.Matches(`button:enabled:not([aria-disabled="true"])`)
		if err != nil || !enabled {
			continue
		}
		visible, err := button.Visible()
		if err != nil || !visible {
			continue
		}
		text, err := button.Text()
		label := strings.Join(strings.Fields(text), " ")
		if err != nil || label == "" || tried[label] {
			continue
		}
		return button, label, nil
	}
	return nil, "", page.GetContext().Err()
}

// collector turns the raw CDP event stream into accepted candidates. Every
// method is safe to call from the event loop and the waiting goroutine.
type collector struct {
	req       Request
	start     time.Time
	rootFrame proto.PageFrameID

	mu         sync.Mutex
	source     string
	pending    map[string]*requestChain
	accepted   []*Candidate
	firstMatch time.Time
	docStatus  int
	loadedAt   time.Time
}

type requestHop struct {
	Candidate
	responseKnown bool
	wantsExtra    bool
	hasExtra      bool
	discarded     bool
}

type requestChain struct {
	hops  []*requestHop
	extra []proto.NetworkHeaders
}

func newCollector(req Request) *collector {
	return &collector{req: req, source: "default", start: time.Now(), pending: map[string]*requestChain{}}
}

func (c *collector) resetForSource(source string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.firstMatch.IsZero() || c.docStatus == 403 {
		return false
	}
	c.pending = map[string]*requestChain{}
	c.source = SourceID(source)
	c.accepted = nil
	c.firstMatch = time.Time{}
	c.start = time.Now()
	// Switching an embed or starting a player need not fire a top-level load.
	c.loadedAt = c.start
	return true
}

func (c *collector) request(ev *proto.NetworkRequestWillBeSent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	candidate := &Candidate{
		Source:   c.source,
		URL:      ev.Request.URL,
		Kind:     string(ev.Type),
		Headers:  headerMap(ev.Request.Headers),
		Frame:    string(ev.FrameID),
		Observed: time.Since(c.start),
	}

	id := string(ev.RequestID)
	chain := c.pending[id]
	if chain == nil {
		chain = &requestChain{}
		c.pending[id] = chain
	}
	if len(chain.hops) > 0 {
		previous := chain.hops[len(chain.hops)-1]
		previous.discarded = true
		previous.responseKnown = true
		previous.wantsExtra = ev.RedirectHasExtraInfo
		c.evaluateLocked(previous)
	}
	chain.hops = append(chain.hops, &requestHop{Candidate: *candidate})
	c.mergeExtraLocked(chain)
}

func (c *collector) response(ev *proto.NetworkResponseReceived) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if chain := c.pending[string(ev.RequestID)]; chain != nil && len(chain.hops) > 0 {
		candidate := chain.hops[len(chain.hops)-1]
		candidate.MIME = ev.Response.MIMEType
		candidate.Status = ev.Response.Status
		candidate.Kind = string(ev.Type)
		candidate.responseKnown = true
		candidate.wantsExtra = ev.HasExtraInfo
		c.mergeExtraLocked(chain)
		c.evaluateLocked(candidate)
	}
	// A bot check replaces the page itself, so only the top document's status
	// is meaningful; sub-resource failures are normal on ad-heavy pages.
	if ev.Type == proto.NetworkResourceTypeDocument && ev.Response.URL == c.req.PageURL && ev.FrameID == c.rootFrame {
		c.docStatus = ev.Response.Status
	}
}

func (c *collector) extraInfo(ev *proto.NetworkRequestWillBeSentExtraInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := string(ev.RequestID)
	chain := c.pending[id]
	if chain == nil {
		chain = &requestChain{}
		c.pending[id] = chain
	}
	chain.extra = append(chain.extra, ev.Headers)
	c.mergeExtraLocked(chain)
}

func (c *collector) mergeExtraLocked(chain *requestChain) {
	// ExtraInfo is ordered within its own stream, not against request/response
	// events. Wait for each hop's flag before consuming or skipping its slot.
	for _, hop := range chain.hops {
		if !hop.responseKnown {
			break
		}
		if !hop.wantsExtra || hop.hasExtra {
			continue
		}
		if len(chain.extra) == 0 {
			break
		}
		for key, value := range headerMap(chain.extra[0]) {
			for old := range hop.Headers {
				if strings.EqualFold(old, key) {
					delete(hop.Headers, old)
				}
			}
			hop.Headers[key] = value
		}
		chain.extra = chain.extra[1:]
		hop.hasExtra = true
		c.evaluateLocked(hop)
	}
}

// data accumulates the response volume for a request. A candidate's byte
// count is re-evaluated as it grows, so a predicate can hold off on a track
// until enough of it has arrived to prove it is not an init-segment probe.
func (c *collector) data(ev *proto.NetworkDataReceived) {
	c.mu.Lock()
	defer c.mu.Unlock()
	chain := c.pending[string(ev.RequestID)]
	if chain == nil || len(chain.hops) == 0 {
		return
	}
	hop := chain.hops[len(chain.hops)-1]
	hop.Bytes += int64(ev.DataLength)
	c.evaluateLocked(hop)
}

func (c *collector) failed(ev *proto.NetworkLoadingFailed) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if chain := c.pending[string(ev.RequestID)]; chain != nil && len(chain.hops) > 0 {
		hop := chain.hops[len(chain.hops)-1]
		hop.discarded = true
		c.evaluateLocked(hop)
	}
}

func (c *collector) evaluateLocked(hop *requestHop) {
	wanted := !hop.discarded && hop.Status >= 200 && hop.Status < 300 &&
		(!hop.wantsExtra || hop.hasExtra) && c.req.Accept(hop.Candidate)
	for i, candidate := range c.accepted {
		if candidate == &hop.Candidate {
			if wanted {
				wanted = false // Already retained; still re-evaluate readiness.
			} else {
				c.accepted = append(c.accepted[:i], c.accepted[i+1:]...)
			}
			break
		}
	}
	if wanted {
		c.accepted = append(c.accepted, &hop.Candidate)
	}
	for _, candidate := range c.accepted {
		if c.req.Ready == nil || c.req.Ready(*candidate) {
			if c.firstMatch.IsZero() {
				c.firstMatch = time.Now()
			}
			return
		}
	}
	c.firstMatch = time.Time{}
}

func (c *collector) loaded() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loadedAt.IsZero() {
		c.loadedAt = time.Now()
	}
}

// exhausted reports that the page finished loading and then stayed quiet long
// enough that no media is coming. Without it a page that loads but never plays
// can only ever fail on the capture deadline, which is both slow and mute:
// settled never fires while nothing has matched, so ErrNoMedia is unreachable.
func (c *collector) exhausted() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.firstMatch.IsZero() && !c.loadedAt.IsZero() && time.Since(c.loadedAt) >= noMediaGrace
}

// observed summarises what the page actually requested. A capture that
// matched nothing is otherwise undiagnosable: the log cannot distinguish a
// player that never started from one whose media the predicate rejected.
func (c *collector) observed() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	kinds := map[string]int{}
	media := map[string]int{}
	knownExt := map[string]bool{
		"aac": true, "flac": true, "m4a": true, "m4s": true, "m3u8": true,
		"mkv": true, "mov": true, "mp3": true, "mp4": true, "mpd": true,
		"oga": true, "ogg": true, "ts": true, "wav": true, "webm": true,
	}
	mimeBucket := func(mime string) string {
		switch mime {
		case "image/gif", "image/png", "image/jpeg", "image/webp",
			"video/mp4", "video/webm", "video/ogg", "audio/mpeg", "audio/mp4", "audio/ogg", "audio/webm":
			return mime
		case "application/dash+xml":
			return "playlist/dash"
		case "application/vnd.apple.mpegurl", "application/x-mpegurl":
			return "playlist/hls"
		case "":
			return "-"
		}
		if strings.HasPrefix(mime, "video/") {
			return "video/other"
		}
		if strings.HasPrefix(mime, "audio/") {
			return "audio/other"
		}
		return "other"
	}
	total := 0
	for _, chain := range c.pending {
		if len(chain.hops) == 0 {
			continue
		}
		hop := chain.hops[len(chain.hops)-1]
		total++
		kind := hop.Kind
		if kind == "" {
			kind = "pending"
		}
		kinds[kind]++

		retained := false
		for _, candidate := range c.accepted {
			if candidate == &hop.Candidate {
				retained = true
				break
			}
		}
		mime := strings.ToLower(strings.TrimSpace(strings.SplitN(hop.MIME, ";", 2)[0]))
		path := strings.ToLower(strings.SplitN(strings.SplitN(hop.URL, "?", 2)[0], "#", 2)[0])
		ext := ""
		if dot := strings.LastIndex(path, "."); dot >= 0 && dot+1 < len(path) && !strings.Contains(path[dot+1:], "/") {
			ext = path[dot+1:]
		}
		relevant := kind == "Media" || strings.HasPrefix(mime, "video/") ||
			strings.HasPrefix(mime, "audio/") || mime == "application/dash+xml" ||
			mime == "application/vnd.apple.mpegurl" || mime == "application/x-mpegurl" || knownExt[ext]
		if relevant && !retained {
			mime = mimeBucket(mime)
			if ext == "" || (!knownExt[ext] && !(kind == "Media" && ext == "gif")) {
				ext = "-"
			}
			bytes := "small"
			if hop.Bytes >= 64<<10 {
				bytes = "large"
			}
			signature := fmt.Sprintf("status=%d,type=%s,mime=%s,ext=%s,bytes=%s,discarded=%t,awaiting-extra=%t",
				hop.Status, kind, mime, ext, bytes, hop.discarded, hop.wantsExtra && !hop.hasExtra)
			media[signature]++
		}
	}
	names := make([]string, 0, len(kinds))
	for kind := range kinds {
		names = append(names, kind)
	}
	sort.Slice(names, func(i, j int) bool {
		if kinds[names[i]] != kinds[names[j]] {
			return kinds[names[i]] > kinds[names[j]]
		}
		return names[i] < names[j]
	})
	parts := make([]string, 0, len(names))
	for _, kind := range names {
		parts = append(parts, fmt.Sprintf("%s:%d", kind, kinds[kind]))
	}
	breakdown := strings.Join(parts, ",")
	if breakdown == "" {
		breakdown = "none"
	}
	if len(media) > 0 {
		names := make([]string, 0, len(media))
		for signature := range media {
			names = append(names, signature)
		}
		sort.Slice(names, func(i, j int) bool {
			if media[names[i]] != media[names[j]] {
				return media[names[i]] > media[names[j]]
			}
			return names[i] < names[j]
		})
		shown := len(names)
		if shown > 8 {
			shown = 8
		}
		parts := make([]string, 0, shown+1)
		for _, signature := range names[:shown] {
			parts = append(parts, fmt.Sprintf("%s:%d", signature, media[signature]))
		}
		if len(names) > shown {
			other := 0
			for _, signature := range names[shown:] {
				other += media[signature]
			}
			parts = append(parts, fmt.Sprintf("other:%d", other))
		}
		breakdown += " media=" + strings.Join(parts, ";")
	}
	return fmt.Sprintf("document=%d requests=%d accepted=%d kinds=%s",
		c.docStatus, total, len(c.accepted), breakdown)
}

func (c *collector) challenged() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.docStatus == 403 && len(c.accepted) == 0
}

// challengeHosts serve the interactive bot checks a page can embed as a frame.
// Their loader script is harmless and commonly present on every page; only a
// frame document means a check is actually on screen.
var challengeHosts = []string{"challenges.cloudflare.com"}

func isChallengeFrame(kind, raw string) bool {
	if kind != string(proto.NetworkResourceTypeDocument) {
		return false
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	for _, host := range challengeHosts {
		if strings.EqualFold(parsed.Host, host) {
			return true
		}
	}
	return false
}

// awaitingCheck reports whether the current source loaded a challenge frame.
// The top document is a normal 200 in that case, so it is the frame alone that
// separates "waiting on a human" from "this source has no media".
func (c *collector) awaitingCheck() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, chain := range c.pending {
		for _, hop := range chain.hops {
			if isChallengeFrame(hop.Kind, hop.URL) {
				return true
			}
		}
	}
	return false
}

// noMediaError explains a source that ended without media. It is only
// consulted once every source and play button has been tried: a check that
// passed on its own lets the player load and is handled like any other page.
func (c *collector) noMediaError() error {
	if c.awaitingCheck() {
		return fmt.Errorf("%w: page is waiting on an interactive check instead of the player: %s", ErrChallenged, c.observed())
	}
	return fmt.Errorf("%w: %s", ErrNoMedia, c.observed())
}

// settled reports the accepted candidates once the settle window has passed
// since the first ready match, so late variants and subtitles are still collected.
func (c *collector) settled() ([]Candidate, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.firstMatch.IsZero() {
		return nil, false
	}
	if time.Since(c.firstMatch) < c.req.Settle {
		return nil, false
	}
	return c.snapshotLocked(), true
}

func (c *collector) matches() []Candidate {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshotLocked()
}

func (c *collector) snapshotLocked() []Candidate {
	out := make([]Candidate, 0, len(c.accepted))
	for _, candidate := range c.accepted {
		copy := *candidate
		copy.Headers = maps.Clone(candidate.Headers)
		out = append(out, copy)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Observed < out[j].Observed })
	return out
}

func headerMap(headers proto.NetworkHeaders) map[string]string {
	out := make(map[string]string, len(headers))
	for key, value := range headers {
		out[key] = value.String()
	}
	return out
}
