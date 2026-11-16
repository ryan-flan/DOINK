// Package runner is the watch-and-post loop: read the SavedVariables file,
// post what hasn't been posted, remember it.
package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ryan-flan/DOINK/companion/internal/config"
	"github.com/ryan-flan/DOINK/companion/internal/discord"
	"github.com/ryan-flan/DOINK/companion/internal/savedvars"
	"github.com/ryan-flan/DOINK/companion/internal/state"
	"github.com/ryan-flan/DOINK/companion/internal/status"
	"github.com/ryan-flan/DOINK/companion/internal/watcher"
	"github.com/ryan-flan/DOINK/companion/internal/wowhead"
)

// maxRetryDelay caps the back-off after failed posts.
const maxRetryDelay = 60 * time.Second

// ErrNoWebhook: a character's events are waiting for a webhook. Nothing
// will change until the SavedVariables file (an in-game webhook) or
// config.toml does, so there is nothing to retry.
var ErrNoWebhook = errors.New("no webhook")

// backoff is the wait after n consecutive failed passes: the poll
// interval doubled n times, capped at maxRetryDelay (doubling without a
// cap overflows after ~30 failures and went negative, 2026-11-06).
func backoff(pollSeconds float64, n int) time.Duration {
	d := duration(pollSeconds)
	for i := 0; i < n && d < maxRetryDelay; i++ {
		d *= 2
	}
	return min(d, maxRetryDelay)
}

// Deps is everything the loop works with.
type Deps struct {
	Config  *config.Config // pointer: reloaded live
	State   *state.State
	Sender  discord.Sender
	Forward Forwarder // needed when forward_url is set (a dry run never calls it)
	Status  *status.Status
	Items   *wowhead.Cache // nil when wowhead is off
	Log     *slog.Logger
	Version string
	// Started, if set, is called once Run is watching its files (after
	// Status.Watching), so startup warnings set there aren't cleared by it.
	Started func()
}

// WebhookFor picks a character's webhook: its own in-game one, else the
// account-wide in-game one, else config.toml's. An addon older than v0.20.0
// still stores a Forever character's own webhook under "Name Surname-Realm":
// if exactly one such key exists, it is this character's.
func WebhookFor(key string, gameHooks map[string]string, cfg *config.Config) string {
	if url := gameHooks[key]; url != "" {
		return url
	}
	var old string
	for k, url := range gameHooks {
		if url != "" && strings.HasPrefix(k, key+"-") {
			if old != "" {
				old = ""
				break
			}
			old = url
		}
	}
	if old != "" {
		return old
	}
	if url := gameHooks["*"]; url != "" {
		return url
	}
	return cfg.WebhookURL
}

// carryOver moves posting history saved under an older key for e's
// character to its current key: the pre-surname key (v0.2.0), and on
// Forever the realm keys used before v0.20.0. Without it the character
// looks new and up to max_backlog old events post again.
func carryOver(d Deps, e savedvars.Event) {
	key := e.Key()
	if legacy := e.LegacyKey(); legacy != key && d.State.Rename(legacy, key) {
		d.Log.Info(fmt.Sprintf("%s: carried over posting history from %s", key, legacy))
	}
	if e.Surname == "" {
		return
	}
	if from, ok := d.State.Adopt(key, key+"-"+e.Realm, key+"-"); ok {
		d.Log.Info(fmt.Sprintf("%s: carried over posting history from %s", key, from))
	}
}

// newestEntry keeps the events of the character's most recently written
// entry when the file has several. An addon older than v0.20.0 on Forever
// may hold "Flano Wren-Some Realm" and "Flano Wren-" (realm blank since
// the 2026-11-20 hotfix), each with its own seq counter; both are "Flano
// Wren" now, and only the one still being written is current.
func newestEntry(d Deps, key string, events []savedvars.Event) []savedvars.Event {
	type mark struct {
		ts  int64
		seq int
	}
	newest := map[int]mark{}
	for _, e := range events {
		m := newest[e.Block]
		if e.HasTS && e.TS > m.ts {
			m.ts = e.TS
		}
		m.seq = max(m.seq, e.Seq)
		newest[e.Block] = m
	}
	if len(newest) < 2 {
		return events
	}
	best, first := 0, true
	for b, m := range newest {
		bm := newest[best]
		if first || m.ts > bm.ts || (m.ts == bm.ts && (m.seq > bm.seq || (m.seq == bm.seq && b > best))) {
			best, first = b, false
		}
	}
	var kept []savedvars.Event
	for _, e := range events {
		if e.Block == best {
			kept = append(kept, e)
		}
	}
	d.Log.Warn(fmt.Sprintf("%s: saved under %d entries; using the newest. Update the addon to merge them.", key, len(newest)))
	return kept
}

// item is Wowhead's details for a loot or mount event with an integer
// item id.
func item(d Deps, e savedvars.Event) *wowhead.Item {
	if d.Items == nil || (e.Type != "loot" && e.Type != "mount") {
		return nil
	}
	id, ok := e.Data["item_id"].(float64)
	if !ok || id != math.Trunc(id) || id > math.MaxInt32 {
		return nil
	}
	return d.Items.Lookup(int(id))
}

// forwardOnly handles a character that has forward_url but no webhook: the
// endpoint is the only destination, so nothing is given up on. Each event
// is recorded once delivered; a failure is returned for a retry.
func forwardOnly(d Deps, key string, events []savedvars.Event, firstSightBacklog int) error {
	sent, err := forwardEvents(d, key, events)
	for _, e := range events[:sent] {
		if !discord.RecordOnly(e.Type) {
			d.Status.Posted(e.FullName(), e.Type)
		}
		d.State.MarkPosted(key, e.Seq, firstSightBacklog)
	}
	if err != nil {
		host := forwardHost(d.Config.ForwardURL)
		d.Log.Error(fmt.Sprintf("%s: forwarding to %s failed: %v", key, host, err))
		d.Status.Failed(fmt.Sprintf("forwarding to %s failed: %v", host, err))
	}
	return err
}

// PostEvents posts events (one character, ascending seq) and records each
// one. It returns ErrNoWebhook when there is no usable webhook, else the
// post error; state is saved after each message, so a retry resumes
// cleanly. img, when set, is attached to the message and shown on its first
// embed: realtime posts one event at a time, so it belongs to that event.
//
// Record-only types (discord.RecordOnly: logins and logouts) are recorded
// and forwarded like the rest but never posted.
//
// With forward_url set, each event is also forwarded at the moment it is
// recorded (so never twice). Next to Discord that is best effort: the
// first failure is logged and the rest of this call isn't forwarded, so an
// endpoint that is down can't hold Discord up. Without any webhook the
// endpoint is the destination (forwardOnly).
func PostEvents(d Deps, key string, events []savedvars.Event, gameHooks map[string]string, firstSightBacklog int, img *discord.Attachment) error {
	url := WebhookFor(key, gameHooks, d.Config)
	forwarding := d.Config.ForwardURL != ""
	if len(events) > 0 && !d.Config.DryRun {
		who := events[len(events)-1].FullName()
		if url == "" && forwarding {
			return forwardOnly(d, key, events, firstSightBacklog)
		}
		if url == "" {
			d.Log.Error(fmt.Sprintf("%s: no webhook. Set one in game (/doink webhook <url>) or in config.toml", key))
			d.Status.Failed(fmt.Sprintf("no webhook for %s. Set one in game: /doink webhook <url>, or in config.toml", who))
			return ErrNoWebhook // state untouched: these post once a webhook exists
		}
		if !discord.IsWebhookURL(url) {
			d.Log.Error(fmt.Sprintf("%s: webhook isn't a Discord webhook URL", key))
			d.Status.Failed("bad webhook for " + who)
			return ErrNoWebhook
		}
	}
	if url == "" {
		url = "dry-run"
	}
	verb := "posted"
	if d.Config.DryRun {
		verb = "printed"
	}
	for start := 0; start < len(events); start += discord.MaxEmbedsPerMessage {
		batch := events[start:min(start+discord.MaxEmbedsPerMessage, len(events))]
		embeds := make([]discord.Embed, 0, len(batch))
		names := make([]string, 0, len(batch))
		for _, e := range batch {
			if discord.RecordOnly(e.Type) {
				continue
			}
			embeds = append(embeds, discord.BuildEmbed(e, item(d, e)))
			names = append(names, fmt.Sprintf("#%d %s", e.Seq, e.Type))
		}
		var err error
		if len(embeds) > 0 {
			err = d.Sender.SendWithImage(url, embeds, img)
		}
		switch {
		case len(embeds) == 0:
			// Only record-only events: nothing to post.
		case errors.Is(err, discord.ErrRejected):
			// The message itself is wrong; retrying would block every
			// later event of this character behind it. Drop the batch.
			d.Log.Error(fmt.Sprintf("%s: skipped %s: %v", key, strings.Join(names, ", "), err))
			d.Status.Failed(fmt.Sprintf("Discord rejected %s; skipped", strings.Join(names, ", ")))
		case err != nil:
			d.Log.Error(fmt.Sprintf("%s: post failed: %v", key, err))
			d.Status.Failed(fmt.Sprintf("posting to Discord failed: %v", err))
			return err
		default:
			with := ""
			if img != nil {
				with = " with screenshot"
			}
			d.Log.Info(fmt.Sprintf("%s: %s %s%s", key, verb, strings.Join(names, ", "), with))
		}
		for _, e := range batch {
			if err == nil && !discord.RecordOnly(e.Type) {
				d.Status.Posted(e.FullName(), e.Type)
			}
			d.State.MarkPosted(key, e.Seq, firstSightBacklog) // posted, or dropped for good
		}
		if forwarding {
			if sent, ferr := forwardEvents(d, key, batch); ferr != nil {
				forwarding = false
				d.Log.Warn(fmt.Sprintf("%s: forwarding to %s failed: %v; %d events not forwarded",
					key, forwardHost(d.Config.ForwardURL), ferr, len(events)-start-sent))
			}
		}
	}
	return nil
}

// Process posts every event in the file that hasn't been posted. It
// returns nil when nothing is left, ErrNoWebhook when the only events
// left are waiting for a webhook, else an error worth retrying.
func Process(d Deps, path string) error {
	file, err := os.ReadFile(path)
	if err != nil {
		d.Log.Warn(fmt.Sprintf("can't read %s: %v", path, err))
		return err
	}
	gameHooks := savedvars.ParseWebhooks(file)
	var keys []string
	byChar := map[string][]savedvars.Event{}
	for _, e := range savedvars.ParseEvents(file) {
		k := e.Key()
		if _, seen := byChar[k]; !seen {
			keys = append(keys, k)
		}
		byChar[k] = append(byChar[k], e)
	}

	var result error
	for _, key := range keys {
		events := newestEntry(d, key, byChar[key])
		sort.SliceStable(events, func(i, j int) bool { return events[i].Seq < events[j].Seq })
		newest := events[len(events)-1].Seq
		carryOver(d, events[len(events)-1])
		_, haveLast := d.State.LastSeen(key)

		// A wipe shows as the file going backwards. Compare with what the
		// file last showed, never with last_seen, which may run ahead of it.
		if fileSeen, known := d.State.FileSeen(key); known && newest < fileSeen {
			d.Log.Warn(fmt.Sprintf("%s: newest seq %d is below the %d the file showed before. SavedVariables reset? Starting over.",
				key, newest, fileSeen))
			d.State.Forget(key)
			haveLast = false
		}

		var fresh []savedvars.Event
		if !haveLast {
			// First time this character is seen: don't dump the whole
			// 500-entry ring buffer into Discord.
			if n := d.Config.MaxBacklog; n > 0 {
				fresh = events[max(0, len(events)-n):]
			}
			if skipped := len(events) - len(fresh); skipped > 0 {
				d.Log.Info(fmt.Sprintf("%s: new character, skipping %d older events", key, skipped))
			}
		} else {
			for _, e := range events {
				if d.State.IsPending(key, e.Seq) {
					fresh = append(fresh, e)
				}
			}
		}

		if err := PostEvents(d, key, fresh, gameHooks, 0, nil); err != nil {
			if result == nil || errors.Is(result, ErrNoWebhook) {
				result = err // a retryable failure outranks waiting
			}
			continue
		}
		if !haveLast {
			d.State.Baseline(key, newest) // older ones were skipped on purpose
		} else {
			present := map[int]bool{}
			for _, e := range events {
				present[e.Seq] = true
			}
			d.State.PruneMissing(key, present, newest)
		}
		d.State.MarkFile(key, newest)
	}
	return result
}

// RunOnce processes every file once, then any realtime screenshots; an
// error if any file failed.
func RunOnce(d Deps) error {
	failed := 0
	for _, path := range d.Config.SavedVariablesPaths {
		if Process(d, path) != nil {
			failed++
		}
	}
	if d.Config.Realtime {
		dirs, byDir := ScreenshotDirs(d.Config.SavedVariablesPaths)
		NewShots().Scan(d, dirs, byDir)
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d files had events that couldn't be posted", failed, len(d.Config.SavedVariablesPaths))
	}
	return nil
}

// fileSig is a file's (mtime, size), or "missing".
type fileSig struct {
	missing     bool
	mtime, size int64
}

func statSig(path string) fileSig {
	st, err := os.Stat(path)
	if err != nil {
		return fileSig{missing: true}
	}
	return fileSig{mtime: st.ModTime().UnixNano(), size: st.Size()}
}

func duration(seconds float64) time.Duration {
	return time.Duration(seconds * float64(time.Second))
}

func (d Deps) watch() []*watcher.Watcher {
	var ws []*watcher.Watcher
	suffix := ""
	if d.Config.DryRun {
		suffix = " (dry run)"
	}
	for _, path := range d.Config.SavedVariablesPaths {
		d.Log.Info("watching " + path + suffix)
		ws = append(ws, watcher.New(path))
	}
	d.Status.Watching(len(ws))
	return ws
}

// Run polls the files until ctx is done. If reload is not nil, configPath
// is polled too and a settled change reloads the settings in place.
func Run(ctx context.Context, d Deps, configPath string, reload func() (*config.Config, error)) error {
	watchers := d.watch()
	shots := NewShots()
	shotDirs, svByDir := ScreenshotDirs(d.Config.SavedVariablesPaths)
	if d.Config.Realtime {
		for _, dir := range shotDirs {
			d.Log.Info("realtime: watching " + dir)
		}
	}
	if d.Started != nil {
		d.Started()
	}
	dirty := map[string]bool{}   // changed, or failed and due for a retry
	waiting := map[string]bool{} // events waiting for a webhook: retried on a file or config change only
	failures := 0
	var retryAt time.Time

	cfgSeen := statSig(configPath)
	var cfgPending *fileSig

	for {
		for _, w := range watchers {
			if w.Poll() {
				dirty[w.Path] = true
				delete(waiting, w.Path)
			}
		}
		if len(dirty) > 0 && !time.Now().Before(retryAt) {
			for path := range dirty {
				err := Process(d, path)
				switch {
				case err == nil:
					delete(dirty, path)
				case errors.Is(err, ErrNoWebhook):
					delete(dirty, path) // nothing to retry until the file or config.toml changes
					waiting[path] = true
				}
			}
			if len(dirty) > 0 {
				failures++
				delay := backoff(d.Config.PollInterval, failures)
				d.Log.Info(fmt.Sprintf("retrying in %.0fs", delay.Seconds()))
				retryAt = time.Now().Add(delay)
			} else {
				failures = 0
				if len(waiting) == 0 {
					d.Status.OK()
				}
			}
		}
		if d.Config.Realtime {
			shots.Scan(d, shotDirs, svByDir)
		}

		if reload != nil {
			sig := statSig(configPath)
			switch {
			case sig == cfgSeen:
				cfgPending = nil
			case cfgPending == nil || *cfgPending != sig:
				cfgPending = &sig
			default: // changed and held still for one poll
				cfgSeen, cfgPending = sig, nil
				cfg, err := reload()
				if err != nil {
					d.Log.Warn(fmt.Sprintf("settings not reloaded: %v", err))
					break
				}
				oldPaths := d.Config.SavedVariablesPaths
				// These were consumed at start-up (the Sender's dry run,
				// state persistence, the Wowhead cache, the update
				// checker), so a live change would only half apply.
				startupOnly := cfg.DryRun != d.Config.DryRun || cfg.Wowhead != d.Config.Wowhead ||
					cfg.UpdateCheck != d.Config.UpdateCheck || cfg.UpdateNotify != d.Config.UpdateNotify
				cfg.DryRun, cfg.Wowhead = d.Config.DryRun, d.Config.Wowhead
				cfg.UpdateCheck, cfg.UpdateNotify = d.Config.UpdateCheck, d.Config.UpdateNotify
				*d.Config = *cfg
				d.Log.Info("settings reloaded")
				if startupOnly {
					d.Log.Warn("dry_run, wowhead, update_check and update_notify changes take effect after a restart")
				}
				if !slices.Equal(oldPaths, cfg.SavedVariablesPaths) {
					watchers = d.watch()
					dirty = map[string]bool{}
					shotDirs, svByDir = ScreenshotDirs(cfg.SavedVariablesPaths)
				} else {
					for path := range waiting { // config.toml may now name a webhook
						dirty[path] = true
					}
				}
				waiting = map[string]bool{}
			}
		}

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(duration(d.Config.PollInterval)):
		}
	}
}
