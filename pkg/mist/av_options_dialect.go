package mist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
)

// AVGOPUnitMilliseconds is the gop_unit a MistProcAV advertises when it reads
// gopsize as milliseconds between keyframes. A MistProcAV that advertises no
// gop_unit reads gopsize as a frame count.
const AVGOPUnitMilliseconds = "ms"

// x264PresetIndexUltrafast is the preset an H264 process that sets none gets
// from a MistProcAV that fills in its own preset. A MistProcAV that advertises
// no dialect hands libx264 an empty preset, which libx264 reads as preset index
// 0 (ultrafast); "0" gives libx264 that index, and MistProcAV's NVENC preset
// mapping knows no "0" and keeps NVENC at p4, the preset NVENC runs when no
// preset is set.
const x264PresetIndexUltrafast = "0"

// AVOptionDialect is how the local MistProcAV reads the AV process options the
// platform writes. The platform writes them as a MistProcAV that advertises
// nothing reads them; AdaptAVOptions translates them for one that differs.
type AVOptionDialect struct {
	// GOPUnit is the gop_unit MistProcAV advertises: AVGOPUnitMilliseconds, or ""
	// for a frame count.
	GOPUnit string
	// GenericTune is the tune that runs an encoder with its own tuning, for a
	// MistProcAV that tunes for zerolatency when a process sets no tune; "" when
	// setting no tune already runs the encoder's own tuning. Such a MistProcAV
	// also fills in its own preset when a process sets none.
	GenericTune string
}

// differs reports whether the MistProcAV reads any option differently.
func (d AVOptionDialect) differs() bool {
	return d.GOPUnit == AVGOPUnitMilliseconds || d.GenericTune != ""
}

// ParseAVOptionDialect reads the dialect from the controller's
// capabilities.processes.AV object; nil (no MistProcAV) reads like one that
// advertises nothing.
func ParseAVOptionDialect(av map[string]any) AVOptionDialect {
	var dialect AVOptionDialect
	if unit, ok := av["gop_unit"].(string); ok {
		dialect.GOPUnit = unit
	}
	if optional, ok := av["optional"].(map[string]any); ok {
		dialect.GenericTune = genericTune(optional)
	}
	return dialect
}

// genericTune finds MistProcAV's tune option among its optional options (at
// the top level or inside an option group's "options") and returns "hq" when
// that option defaults to zerolatency and offers hq, the select value that
// runs the encoder with its own tuning.
func genericTune(options map[string]any) string {
	if tune, ok := options["tune"].(map[string]any); ok {
		if tune["default"] != "zerolatency" {
			return ""
		}
		selectable, _ := tune["select"].([]any) //nolint:errcheck // a missing select offers nothing
		for _, entry := range selectable {
			if pair, ok := entry.([]any); ok && len(pair) > 0 && pair[0] == "hq" {
				return "hq"
			}
		}
		return ""
	}
	for _, option := range options {
		group, ok := option.(map[string]any)
		if !ok {
			continue
		}
		if nested, ok := group["options"].(map[string]any); ok {
			if tune := genericTune(nested); tune != "" {
				return tune
			}
		}
	}
	return ""
}

// avCapabilities is the controller's capabilities.processes.AV object, nil when the controller has
// no MistProcAV.
func (c *Client) avCapabilities(ctx context.Context) (map[string]interface{}, error) {
	result, err := c.makeAPIRequestContext(ctx, map[string]interface{}{"capabilities": true})
	if err != nil {
		return nil, err
	}
	capabilities, ok := result["capabilities"].(map[string]interface{})
	if !ok {
		return nil, errors.New("mist capabilities missing from the API reply")
	}
	processes, ok := capabilities["processes"].(map[string]interface{})
	if !ok {
		return nil, nil
	}
	av, ok := processes["AV"].(map[string]interface{})
	if !ok {
		return nil, nil
	}
	return av, nil
}

// AVOptionDialectContext reads the controller's MistProcAV dialect from its capabilities.
func (c *Client) AVOptionDialectContext(ctx context.Context) (AVOptionDialect, error) {
	av, err := c.avCapabilities(ctx)
	if err != nil {
		return AVOptionDialect{}, err
	}
	return ParseAVOptionDialect(av), nil
}

// HasAdaptableAVOptions reports whether any AV process in the list sets an
// option AdaptAVOptions may translate, so a caller only reads the local
// MistProcAV's dialect when the answer can change the list.
func HasAdaptableAVOptions(processesJSON string) bool {
	var processes []map[string]any
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return false
	}
	for _, p := range processes {
		if p["process"] != "AV" {
			continue
		}
		if _, set := p["gopsize"]; set {
			return true
		}
		if isH264Process(p) && (p["tune"] == nil || p["preset"] == nil) {
			return true
		}
	}
	return false
}

func isH264Process(p map[string]any) bool {
	codec, _ := p["codec"].(string) //nolint:errcheck // a missing codec is not H264
	return strings.EqualFold(codec, "H264")
}

// AdaptAVOptions rewrites the AV processes of a list for a MistProcAV with
// dialect d. A MistProcAV that reads gopsize in milliseconds gets the frame
// count as the duration of that many frames at the process's framerate, with
// gop_unit naming that unit, and none when the process sets no framerate: it
// then follows the source's keyframes. A MistProcAV with a GenericTune gets
// every H264 process that sets no tune with that tune, and one that sets no
// preset with x264PresetIndexUltrafast, so its encoders run as a MistProcAV
// that advertises no dialect runs them. The input is returned unchanged when
// nothing changes or it does not parse.
func AdaptAVOptions(processesJSON string, d AVOptionDialect) string {
	if !d.differs() {
		return processesJSON
	}
	var processes []map[string]any
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return processesJSON
	}
	changed := false
	for _, p := range processes {
		if p["process"] != "AV" {
			continue
		}
		if d.GOPUnit == AVGOPUnitMilliseconds {
			if frames, set := p["gopsize"]; set {
				changed = true
				if ms, ok := gopFramesToMilliseconds(frames, p["framerate"]); ok {
					p["gopsize"] = ms
					// A buffer of the previous release starts this MistProcAV without
					// telling it the unit, and it then reads gopsize as frames.
					p["gop_unit"] = AVGOPUnitMilliseconds
				} else {
					delete(p, "gopsize")
				}
			}
		}
		if d.GenericTune != "" && isH264Process(p) {
			if _, set := p["tune"]; !set {
				p["tune"] = d.GenericTune
				changed = true
			}
			if _, set := p["preset"]; !set {
				p["preset"] = x264PresetIndexUltrafast
				changed = true
			}
		}
	}
	if !changed {
		return processesJSON
	}
	encoded, err := json.Marshal(processes)
	if err != nil {
		return processesJSON
	}
	return string(encoded)
}

// gopFramesToMilliseconds is the duration of frames frames at framerate fps, at
// least 1 ms; false when either is not a positive number.
func gopFramesToMilliseconds(frames, fps any) (int64, bool) {
	count, ok := frames.(float64)
	if !ok || count <= 0 {
		return 0, false
	}
	rate, ok := fps.(float64)
	if !ok || rate <= 0 {
		return 0, false
	}
	return max(1, int64(math.Round(count*1000/rate))), true
}

// StripAVGOPSize removes gopsize from every AV process: the option for a
// MistProcAV whose dialect is not known, where a frame count may be read as
// milliseconds. Without it a frame-count MistProcAV keeps its own default and a
// millisecond one follows the source's keyframes. The input is returned
// unchanged when nothing is removed or it does not parse.
func StripAVGOPSize(processesJSON string) string {
	var processes []map[string]any
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return processesJSON
	}
	removed := false
	for _, p := range processes {
		if _, set := p["gopsize"]; set && p["process"] == "AV" {
			delete(p, "gopsize")
			removed = true
		}
	}
	if !removed {
		return processesJSON
	}
	encoded, err := json.Marshal(processes)
	if err != nil {
		return processesJSON
	}
	return string(encoded)
}

// CapabilityCache holds an answer the local Mist's capabilities gave, such as
// MistProcAV's option dialect. A known answer stays the answer until Invalidate,
// which the caller calls when the Mist payload changed; a failed probe never
// drops it, and Refresh reads it again in the background while it stays the
// answer. Without a known answer one probe runs at a time and every caller
// shares it; after a failed probe the next one waits out a backoff that doubles
// up to maxBackoff.
type CapabilityCache[T any] struct {
	probe        func(context.Context) (T, error)
	probeTimeout time.Duration
	minBackoff   time.Duration
	maxBackoff   time.Duration
	now          func() time.Time

	mu        sync.Mutex
	value     T
	known     bool
	instance  uint64
	inflight  chan struct{}
	backoff   time.Duration
	nextProbe time.Time
	lastErr   error
}

// NewCapabilityCache returns a cache that answers from probe, which is given
// probeTimeout to answer. A failed probe is repeated after minBackoff at the
// earliest, then after twice the previous wait, up to maxBackoff.
func NewCapabilityCache[T any](probe func(context.Context) (T, error), probeTimeout, minBackoff, maxBackoff time.Duration) *CapabilityCache[T] {
	return &CapabilityCache[T]{probe: probe, probeTimeout: probeTimeout, minBackoff: minBackoff, maxBackoff: maxBackoff, now: time.Now}
}

// Value returns the known answer. Without one it starts a probe, unless one is
// running or the backoff of a failed one has not passed, and waits for the
// running probe until ctx ends. known is false when no answer is known; err then
// says why.
func (c *CapabilityCache[T]) Value(ctx context.Context) (value T, known bool, err error) {
	c.mu.Lock()
	if c.known {
		value = c.value
		c.mu.Unlock()
		return value, true, nil
	}
	done := c.inflight
	if done == nil {
		if c.now().Before(c.nextProbe) {
			err = fmt.Errorf("waiting out the backoff of a failed capability read: %w", c.lastErr)
			c.mu.Unlock()
			return value, false, err
		}
		done = c.startProbeLocked()
	}
	c.mu.Unlock()

	select {
	case <-done:
	case <-ctx.Done():
		return value, false, ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.known {
		return c.value, true, nil
	}
	if c.lastErr != nil {
		return value, false, c.lastErr
	}
	return value, false, errors.New("the Mist changed during the capability read")
}

// Prefetch starts a probe when no answer is known and none is running or
// waiting out a backoff, without waiting for it.
func (c *CapabilityCache[T]) Prefetch() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.known && c.inflight == nil && !c.now().Before(c.nextProbe) {
		c.startProbeLocked()
	}
}

// Refresh starts a probe even when an answer is known, unless one is running or
// waiting out a backoff, without waiting for it. The known answer stays the
// answer until the probe succeeds; a failed probe leaves it in place.
func (c *CapabilityCache[T]) Refresh() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inflight == nil && !c.now().Before(c.nextProbe) {
		c.startProbeLocked()
	}
}

func (c *CapabilityCache[T]) startProbeLocked() chan struct{} {
	done := make(chan struct{})
	c.inflight = done
	instance := c.instance
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), c.probeTimeout)
		value, err := c.probe(ctx)
		cancel()
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.inflight == done {
			c.inflight = nil
		}
		// An answer from before an Invalidate may describe the replaced Mist.
		if instance != c.instance {
			return
		}
		if err == nil {
			c.value, c.known, c.lastErr, c.backoff = value, true, nil, 0
			return
		}
		c.lastErr = err
		c.backoff *= 2
		if c.backoff < c.minBackoff {
			c.backoff = c.minBackoff
		}
		if c.backoff > c.maxBackoff {
			c.backoff = c.maxBackoff
		}
		c.nextProbe = c.now().Add(c.backoff)
	}()
	return done
}

// Invalidate forgets the known answer and any backoff; the next Value probes.
func (c *CapabilityCache[T]) Invalidate() {
	var zero T
	c.mu.Lock()
	c.value, c.known, c.lastErr, c.backoff, c.nextProbe = zero, false, nil, 0, time.Time{}
	c.inflight = nil
	c.instance++
	c.mu.Unlock()
}
