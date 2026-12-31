package deej

import (
	"fmt"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/omriharel/deej/pkg/deej/util"
	"github.com/thoas/go-funk"
	"go.uber.org/zap"
)

type sessionMap struct {
	deej   *Deej
	logger *zap.SugaredLogger

	m    map[string][]Session
	lock sync.Locker

	sessionFinder SessionFinder

	lastSessionRefresh time.Time
	unmappedSessions   []Session

	// lastVolumeApply tracks when we last called applyCurrentSliderValues.
	// pactl subscribe events that arrive within a short window after a volume
	// apply are ignored — they were likely triggered by our own SetVolume calls.
	lastVolumeApply time.Time
}

const (
	masterSessionName = "master" // master device volume
	systemSessionName = "system" // system sounds volume
	inputSessionName  = "mic"    // microphone input level

	// some targets need to be transformed before their correct audio sessions can be accessed.
	// this prefix identifies those targets to ensure they don't contradict with another similarly-named process
	specialTargetTransformPrefix = "deej."

	// targets the currently active window (Windows-only, experimental)
	specialTargetCurrentWindow = "current"

	// targets all currently unmapped sessions (experimental)
	specialTargetAllUnmapped = "unmapped"

	// this threshold constant assumes that re-acquiring all sessions is a kind of expensive operation,
	// and needs to be limited in some manner. this value was previously user-configurable through a config
	// key "process_refresh_frequency", but exposing this type of implementation detail seems wrong now
	minTimeBetweenSessionRefreshes = time.Second * 5

	// determines whether the map should be refreshed when a slider moves.
	// this is a bit greedy but allows us to ensure sessions are always re-acquired, which is
	// especially important for process groups (because you can have one ongoing session
	// always preventing lookup of other processes bound to its slider, which forces the user
	// to manually refresh sessions). a cleaner way to do this down the line is by registering to notifications
	// whenever a new session is added, but that's too hard to justify for how easy this solution is
	maxTimeBetweenSessionRefreshes = time.Second * 45
)

// this matches friendly device names (on Windows), e.g. "Headphones (Realtek Audio)"
var deviceSessionKeyPattern = regexp.MustCompile(`^.+ \(.+\)$`)

func newSessionMap(deej *Deej, logger *zap.SugaredLogger, sessionFinder SessionFinder) (*sessionMap, error) {
	logger = logger.Named("sessions")

	m := &sessionMap{
		deej:          deej,
		logger:        logger,
		m:             make(map[string][]Session),
		lock:          &sync.Mutex{},
		sessionFinder: sessionFinder,
	}

	logger.Debug("Created session map instance")

	return m, nil
}

func (m *sessionMap) initialize() error {
	if err := m.getAndAddSessions(); err != nil {
		m.logger.Warnw("Failed to get all sessions during session map initialization", "error", err)
		return fmt.Errorf("get all sessions during init: %w", err)
	}

	m.setupOnConfigReload()
	m.setupOnSliderMove()
	m.setupOnNewSinkInput()
	m.setupPeriodicRefresh()
	m.setupOnChangedSinkInput()

	return nil
}

func (m *sessionMap) release() error {
	if err := m.sessionFinder.Release(); err != nil {
		m.logger.Warnw("Failed to release session finder during session map release", "error", err)
		return fmt.Errorf("release session finder during release: %w", err)
	}

	return nil
}

// assumes the session map is clean!
// only call on a new session map or as part of refreshSessions which calls reset
func (m *sessionMap) getAndAddSessions() error {

	// mark that we're refreshing before anything else
	m.lastSessionRefresh = time.Now()
	m.unmappedSessions = nil

	sessions, err := m.sessionFinder.GetAllSessions()
	if err != nil {
		m.logger.Warnw("Failed to get sessions from session finder", "error", err)
		return fmt.Errorf("get sessions from SessionFinder: %w", err)
	}

	for _, session := range sessions {
		m.add(session)

		if !m.sessionMapped(session) {
			m.logger.Debugw("Tracking unmapped session", "session", session)
			m.unmappedSessions = append(m.unmappedSessions, session)
		}
	}

	m.logger.Infow("Got all audio sessions successfully", "sessionMap", m)

	return nil
}

func (m *sessionMap) setupOnConfigReload() {
	configReloadedChannel := m.deej.config.SubscribeToChanges()
	go func() {
		for range configReloadedChannel {
			m.logger.Info("Detected config reload, attempting to re-acquire all audio sessions")
			m.refreshSessions(false)
		}
	}()
}

func (m *sessionMap) setupOnSliderMove() {
	sliderEventsChannel := m.deej.serial.SubscribeToSliderMoveEvents()
	go func() {
		for event := range sliderEventsChannel {
			m.handleSliderMoveEvent(event)
		}
	}()
}

// setupOnNewSinkInput listens to the PulseAudio event channel provided by the
// session finder. When a new sink input (audio stream) appears, we immediately
// fetch its info, create a session object for it, and apply the current slider
// value — all before the next polling cycle would even fire.
//
// This is the fast path: event-driven instead of timed polling.

func (m *sessionMap) setupOnChangedSinkInput() {
	ch := m.sessionFinder.ChangedSinkInputChannel()
	if ch == nil {
		// not supported on this platform
		return
	}

	const eventCooldown = 5 * time.Millisecond

	go func() {
		for range ch {

			if time.Since(m.lastVolumeApply) < eventCooldown {
				continue
			}

			m.logger.Debugw("PA sink input changed, re-applying slider values")
			m.refreshSessions(true)
			m.applyCurrentSliderValues()
		}
	}()
}

func (m *sessionMap) setupOnNewSinkInput() {
	ch := m.sessionFinder.NewSinkInputChannel()
	if ch == nil {
		// not supported on this platform
		return
	}

	const eventCooldown = 5 * time.Millisecond

	go func() {
		for sinkInputIndex := range ch {
			// Ignore events that arrived within the cooldown window after our own
			// SetVolume calls — pactl subscribe also reports those as 'change' events.
			if time.Since(m.lastVolumeApply) < eventCooldown {
				continue
			}

			m.logger.Debugw("New PA sink input event, scheduling volume enforcement",
				"sinkInputIndex", sinkInputIndex)

			// Full refresh once so the new session is in the map.
			m.refreshSessions(true)
		}
	}()
}

// setupPeriodicRefresh runs a background goroutine that periodically does a full
// session refresh on Linux to clean up stale sessions (apps that closed).
// New sessions are handled immediately via PulseAudio events in setupOnNewSinkInput,
// so no fast-polling is needed here.
func (m *sessionMap) setupPeriodicRefresh() {
	if !util.Linux() {
		return
	}

	go func() {
		ticker := time.NewTicker(time.Second * 5)
		defer ticker.Stop()

		for {
			<-ticker.C
			m.refreshSessions(false)
		}
	}()
}

// performance: explain why force == true at every such use to avoid unintended forced refresh spams
func (m *sessionMap) refreshSessions(force bool) {

	// make sure enough time passed since the last refresh, unless force is true in which case always clear
	if !force && m.lastSessionRefresh.Add(minTimeBetweenSessionRefreshes).After(time.Now()) {
		return
	}

	// clear and release sessions first
	m.clear()

	if err := m.getAndAddSessions(); err != nil {
		m.logger.Warnw("Failed to re-acquire all audio sessions", "error", err)
	} else {
		m.logger.Debug("Re-acquired sessions successfully")

		// immediately apply current slider values to all newly discovered sessions.
		// this ensures that any app that opened audio after the last refresh gets the
		// correct volume right away, without requiring the user to move a slider first.
		m.applyCurrentSliderValues()
	}
}

// applyCurrentSliderValues iterates all slider mappings and applies the last known
// slider percent value to every session currently in the map.
// This is called after a session refresh so that new audio sessions (e.g. a freshly
// started game or browser) immediately receive the volume their slider dictates.
func (m *sessionMap) applyCurrentSliderValues() {
	m.lastVolumeApply = time.Now()

	sliderValues := m.deej.serial.currentSliderPercentValues

	if len(sliderValues) == 0 {
		return
	}

	m.deej.config.SliderMapping.iterate(func(sliderIdx int, targets []string) {
		if sliderIdx >= len(sliderValues) {
			return
		}

		percentValue := sliderValues[sliderIdx]

		// skip sliders that haven't been read yet (initial value -1)
		if percentValue < 0 {
			return
		}

		for _, target := range targets {
			resolvedTargets := m.resolveTarget(target)

			for _, resolvedTarget := range resolvedTargets {
				sessions, ok := m.getMatching(resolvedTarget)
				if !ok {
					continue
				}

				for _, session := range sessions {
					// always set — don't read first. PulseAudio's module-stream-restore
					// may restore a different volume after session creation, so we
					// unconditionally enforce the slider value on every tick.
					if err := session.SetVolume(m.sessionVolume(session, percentValue)); err != nil {
						m.logger.Debugw("Failed to apply slider value to session, will re-acquire on next refresh",
							"target", resolvedTarget,
							"error", err)
						// session is stale (e.g. app closed) — trigger a refresh so it gets cleaned up
						go m.refreshSessions(false)
					} else {
						m.logger.Debugw("Enforced slider value on session",
							"target", resolvedTarget,
							"sliderIdx", sliderIdx,
							"value", m.sessionVolume(session, percentValue))
					}
				}
			}
		}
	})
}

// returns true if a session is not currently mapped to any slider, false otherwise
// special sessions (master, system, mic) and device-specific sessions always count as mapped,
// even when absent from the config. this makes sense for every current feature that uses "unmapped sessions"
func (m *sessionMap) sessionMapped(session Session) bool {

	// count master/system/mic as mapped
	if funk.ContainsString([]string{masterSessionName, systemSessionName, inputSessionName}, session.Key()) {
		return true
	}

	// count device sessions as mapped
	if deviceSessionKeyPattern.MatchString(session.Key()) {
		return true
	}

	matchFound := false

	// look through the actual mappings
	m.deej.config.SliderMapping.iterate(func(sliderIdx int, targets []string) {
		for _, target := range targets {

			// ignore special transforms
			if m.targetHasSpecialTransform(target) {
				continue
			}

			// safe to assume this has a single element because we made sure there's no special transform
			target = m.resolveTarget(target)[0]

			if targetMatchesKey(target, session.Key()) { // vorher: target == session.Key()
				matchFound = true
				return
			}
		}
	})

	return matchFound
}

// sessionVolume returns the volume a session should get for the given slider value
func (m *sessionMap) sessionVolume(session Session, sliderValue float32) float32 {
	if session.Key() == masterSessionName {
		return m.deej.config.MasterVolumeRange.scale(sliderValue)
	}

	return sliderValue
}

func (m *sessionMap) handleSliderMoveEvent(event SliderMoveEvent) {

	// first of all, ensure our session map isn't moldy
	if m.lastSessionRefresh.Add(maxTimeBetweenSessionRefreshes).Before(time.Now()) {
		m.logger.Debug("Stale session map detected on slider move, refreshing")
		m.refreshSessions(true)
	}

	// get the targets mapped to this slider from the config
	targets, ok := m.deej.config.SliderMapping.get(event.SliderID)

	// if slider not found in config, silently ignore
	if !ok {
		return
	}

	targetFound := false
	adjustmentFailed := false

	// for each possible target for this slider...
	for _, target := range targets {

		// resolve the target name by cleaning it up and applying any special transformations.
		// depending on the transformation applied, this can result in more than one target name
		resolvedTargets := m.resolveTarget(target)

		// for each resolved target...
		for _, resolvedTarget := range resolvedTargets {

			// check the map for matching sessions
			sessions, ok := m.getMatching(resolvedTarget)

			// no sessions matching this target - move on
			if !ok {
				continue
			}

			targetFound = true

			// iterate all matching sessions and adjust the volume of each one
			for _, session := range sessions {
				volume := m.sessionVolume(session, event.PercentValue)

				if session.GetVolume() != volume {
					if err := session.SetVolume(volume); err != nil {
						m.logger.Warnw("Failed to set target session volume", "error", err)
						adjustmentFailed = true
					}
				}
			}
		}
	}

	// if we still haven't found a target or the volume adjustment failed, maybe look for the target again.
	// processes could've opened since the last time this slider moved.
	// if they haven't, the cooldown will take care to not spam it up
	if !targetFound {
		m.refreshSessions(false)
	} else if adjustmentFailed {

		// performance: the reason that forcing a refresh here is okay is that we'll only get here
		// when a session's SetVolume call errored, such as in the case of a stale master session
		// (or another, more catastrophic failure happens)
		m.refreshSessions(true)
	}
}

func (m *sessionMap) targetHasSpecialTransform(target string) bool {
	return strings.HasPrefix(target, specialTargetTransformPrefix)
}

func (m *sessionMap) resolveTarget(target string) []string {

	// start by ignoring the case
	target = strings.ToLower(target)

	// look for any special targets first, by examining the prefix
	if m.targetHasSpecialTransform(target) {
		return m.applyTargetTransform(strings.TrimPrefix(target, specialTargetTransformPrefix))
	}

	return []string{target}
}

func (m *sessionMap) applyTargetTransform(specialTargetName string) []string {

	// select the transformation based on its name
	switch specialTargetName {

	// get current active window
	case specialTargetCurrentWindow:
		currentWindowProcessNames, err := util.GetCurrentWindowProcessNames()

		// silently ignore errors here, as this is on deej's "hot path" (and it could just mean the user's running linux)
		if err != nil {
			return nil
		}

		// we could have gotten a non-lowercase names from that, so let's ensure we return ones that are lowercase
		for targetIdx, target := range currentWindowProcessNames {
			currentWindowProcessNames[targetIdx] = strings.ToLower(target)
		}

		// remove dupes
		return funk.UniqString(currentWindowProcessNames)

	// get currently unmapped sessions
	case specialTargetAllUnmapped:
		targetKeys := make([]string, len(m.unmappedSessions))
		for sessionIdx, session := range m.unmappedSessions {
			targetKeys[sessionIdx] = session.Key()
		}

		return targetKeys
	}

	return nil
}

func (m *sessionMap) add(value Session) {
	m.lock.Lock()
	defer m.lock.Unlock()

	key := value.Key()

	existing, ok := m.m[key]
	if !ok {
		m.m[key] = []Session{value}
	} else {
		m.m[key] = append(existing, value)
	}
}

func (m *sessionMap) get(key string) ([]Session, bool) {
	m.lock.Lock()
	defer m.lock.Unlock()

	value, ok := m.m[key]
	return value, ok
}

func (m *sessionMap) clear() {
	m.lock.Lock()
	defer m.lock.Unlock()

	m.logger.Debug("Releasing and clearing all audio sessions")

	for key, sessions := range m.m {
		for _, session := range sessions {
			session.Release()
		}

		delete(m.m, key)
	}

	m.logger.Debug("Session map cleared")
}

func (m *sessionMap) String() string {
	m.lock.Lock()
	defer m.lock.Unlock()

	sessionCount := 0

	for _, value := range m.m {
		sessionCount += len(value)
	}

	return fmt.Sprintf("<%d audio sessions>", sessionCount)
}

// returns true if the target contains glob characters (*, ?, [...])
func isWildcardTarget(target string) bool {
	return strings.ContainsAny(target, "*?[")
}

// matches a (lowercased) config target against a (lowercased) session key,
// supporting glob patterns like "valorant*"
func targetMatchesKey(target, key string) bool {
	if target == key {
		return true
	}

	if !isWildcardTarget(target) {
		return false
	}

	matched, err := path.Match(target, strings.ToLower(key))
	return err == nil && matched
}

// like get(), but also supports glob patterns
func (m *sessionMap) getMatching(target string) ([]Session, bool) {

	// exact match first: cheap, and keeps keys that happen to contain
	// glob characters (e.g. a weird exe name) working as before
	if sessions, ok := m.get(target); ok {
		return sessions, true
	}

	if !isWildcardTarget(target) {
		return nil, false
	}

	m.lock.Lock()
	defer m.lock.Unlock()

	var result []Session
	for key, sessions := range m.m {
		if targetMatchesKey(target, key) {
			result = append(result, sessions...)
		}
	}

	return result, len(result) > 0
}
