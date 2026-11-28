package adaptive

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/brutella/hap/characteristic"
	"github.com/brutella/hap/log"
	"github.com/brutella/hap/service"
	"github.com/brutella/hap/tlv8"
)

// Options configures a Controller.
type Options struct {
	// Lightbulb is the service the transition characteristics are added to.
	Lightbulb *service.Lightbulb
	// Brightness and ColorTemperature must already be added to Lightbulb.
	Brightness       *characteristic.Brightness
	ColorTemperature *characteristic.ColorTemperature
	// SetColorTemperature drives the physical device. Called on every tick and
	// on brightness changes while AL is active. Must be safe to call from a
	// goroutine.
	SetColorTemperature func(mired int) error
	// Now returns the current time; defaults to time.Now. Injectable for tests.
	Now func() time.Time
	// OnStateChange (optional) is called after the active transition changes
	// (enable, disable, renew). The host re-persists Serialize() output.
	OnStateChange func()
}

// Controller implements Adaptive Lighting for one Lightbulb.
type Controller struct {
	opts Options
	now  func() time.Time

	supported *characteristic.SupportedCharacteristicValueTransitionConfiguration
	control   *characteristic.CharacteristicValueTransitionControl
	count     *characteristic.CharacteristicValueActiveTransitionCount

	mu     sync.Mutex
	active *activeTransition
	timer  *time.Timer
}

// activeTransition is the running schedule (also the serialized form).
type activeTransition struct {
	IID              uint64
	BrightnessIID    uint64
	TransitionID     []byte
	StartTimeBuf     []byte
	Unknown3         []byte
	StartMillis      int64
	TimeOffsetMillis int64 // localNow - startMillis at setup, absorbs clock skew
	Curve            []curvePoint
	Range            brightnessRange
	UpdateInterval   time.Duration
	NotifyThreshold  time.Duration
}

func NewController(opts Options) *Controller {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	c := &Controller{
		opts:      opts,
		now:       opts.Now,
		supported: characteristic.NewSupportedCharacteristicValueTransitionConfiguration(),
		control:   characteristic.NewCharacteristicValueTransitionControl(),
		count:     characteristic.NewCharacteristicValueActiveTransitionCount(),
	}

	opts.Lightbulb.AddC(c.supported.C)
	opts.Lightbulb.AddC(c.control.C)
	opts.Lightbulb.AddC(c.count.C)

	// Supported config is computed lazily so characteristic IIDs are assigned.
	c.supported.ValueRequestFunc = func(*http.Request) (interface{}, int) {
		b, err := c.buildSupportedConfig()
		if err != nil {
			return nil, -70402
		}
		return base64Std(b), 0
	}

	c.control.SetValueRequestFunc = func(v interface{}, r *http.Request) (interface{}, int) {
		return c.handleControlWrite(v, r)
	}
	c.control.ValueRequestFunc = func(*http.Request) (interface{}, int) {
		b, err := c.buildControlReadValue()
		if err != nil {
			return nil, -70402
		}
		return base64Std(b), 0
	}

	return c
}

func (c *Controller) buildSupportedConfig() ([]byte, error) {
	return tlv8.Marshal(supportedConfig{
		Entries: []supportedEntry{
			{IID: c.opts.Brightness.C.Id, TransitionType: transitionTypeBrightness},
			{IID: c.opts.ColorTemperature.C.Id, TransitionType: transitionTypeColorTemperature},
		},
	})
}

func base64Std(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// IsActive reports whether an Adaptive Lighting transition is running.
func (c *Controller) IsActive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.active != nil
}

func (c *Controller) handleControlWrite(v interface{}, r *http.Request) (interface{}, int) {
	str, ok := v.(string)
	if !ok {
		return nil, -70410
	}
	// Raw transition-control payload, for reverse-engineering / golden-test
	// capture. Gated: emits only when hap debug logging is enabled.
	log.Debug.Printf("adaptive: transition control write %s", str)
	raw, err := base64.StdEncoding.DecodeString(str)
	if err != nil {
		return nil, -70410
	}

	var w controlWrite
	if err := tlv8.Unmarshal(raw, &w); err != nil {
		return nil, -70410
	}

	if w.Update != nil {
		cfg := w.Update.Config
		// An update without the enable flag (iid only) means disable.
		if cfg.Enabled != 1 || len(cfg.Curve.Entries) == 0 {
			c.Disable()
			b, _ := tlv8.Marshal(struct {
				Update []byte `tlv8:"2"`
			}{Update: []byte{}})
			return base64Std(b), 0
		}
		if err := c.enable(cfg); err != nil {
			c.Disable()
			return nil, -70402
		}
		c.mu.Lock()
		params, timeSince := c.statusLocked()
		iid := c.active.IID
		c.mu.Unlock()
		body, _ := buildStatusResponse(iid, params, timeSince)
		return base64Std(body), 0
	}

	if w.Read != nil {
		b, err := c.buildControlReadValue()
		if err != nil {
			return nil, -70402
		}
		return base64Std(b), 0
	}

	return base64Std([]byte{}), 0
}

func (c *Controller) enable(cfg valueTransitionConfig) error {
	curve := make([]curvePoint, len(cfg.Curve.Entries))
	for i, e := range cfg.Curve.Entries {
		curve[i] = curvePoint{
			Temperature:      float64(e.Temperature),
			AdjustmentFactor: float64(e.AdjustmentFactor),
			TransitionTime:   int64(e.TransitionOffset),
			Duration:         int64(e.Duration),
		}
	}
	startMillis := startTimeMillis(cfg.Parameters.StartTime)
	updateInterval := time.Duration(cfg.UpdateInterval) * time.Millisecond
	if updateInterval <= 0 {
		updateInterval = 60 * time.Second
	}

	c.mu.Lock()
	c.active = &activeTransition{
		IID:              cfg.IID,
		BrightnessIID:    cfg.Curve.AdjustmentIID,
		TransitionID:     cfg.Parameters.TransitionID,
		StartTimeBuf:     cfg.Parameters.StartTime,
		Unknown3:         cfg.Parameters.Unknown3,
		StartMillis:      startMillis,
		TimeOffsetMillis: c.now().UnixMilli() - startMillis,
		Curve:            curve,
		Range:            brightnessRange{Min: int(cfg.Curve.MultiplierRange.Min), Max: int(cfg.Curve.MultiplierRange.Max)},
		UpdateInterval:   updateInterval,
		NotifyThreshold:  time.Duration(cfg.NotifyIntervalThreshold) * time.Millisecond,
	}
	c.mu.Unlock()

	c.count.SetValue(1)
	c.tick()
	if c.opts.OnStateChange != nil {
		c.opts.OnStateChange()
	}
	return nil
}

// tick computes and applies the colour temperature for "now" and schedules the
// next update. Safe to call while active; a no-op if AL was disabled.
func (c *Controller) tick() {
	c.mu.Lock()
	if c.active == nil {
		c.mu.Unlock()
		return
	}
	at := c.active
	offset := c.now().UnixMilli() - at.TimeOffsetMillis - at.StartMillis
	brightness := c.opts.Brightness.Value()
	mired, ok := evaluate(at.Curve, offset, brightness, at.Range)
	interval := at.UpdateInterval
	c.mu.Unlock()

	if !ok {
		c.Disable() // curve exhausted
		return
	}

	mired = clampCT(c.opts.ColorTemperature, mired)

	if err := c.opts.SetColorTemperature(mired); err == nil {
		// Reflect on the characteristic for the Home UI without re-triggering a
		// remote-write callback (SetValue uses a nil request).
		c.opts.ColorTemperature.SetValue(mired)
	}

	c.mu.Lock()
	if c.active != nil {
		if c.timer != nil {
			c.timer.Stop()
		}
		c.timer = time.AfterFunc(interval, c.tick)
	}
	c.mu.Unlock()
}

// Disable stops Adaptive Lighting and clears all state.
func (c *Controller) Disable() {
	c.mu.Lock()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	wasActive := c.active != nil
	c.active = nil
	c.mu.Unlock()

	if wasActive {
		c.count.SetValue(0)
		if c.opts.OnStateChange != nil {
			c.opts.OnStateChange()
		}
	}
}

// Stop halts the background tick timer without clearing persisted state or
// invoking OnStateChange. Safe to call multiple times or when inactive.
func (c *Controller) Stop() {
	c.mu.Lock()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.active = nil
	c.mu.Unlock()
}

// statusLocked builds the parameters + time-since-start for a response. Caller
// must hold c.mu and c.active must be non-nil.
func (c *Controller) statusLocked() (transitionParameters, uint64) {
	at := c.active
	params := transitionParameters{
		TransitionID: at.TransitionID,
		StartTime:    at.StartTimeBuf,
		Unknown3:     at.Unknown3,
	}
	timeSince := c.now().UnixMilli() - at.TimeOffsetMillis - at.StartMillis
	if timeSince < 0 {
		timeSince = 0
	}
	return params, uint64(timeSince)
}

func clampCT(ct *characteristic.ColorTemperature, v int) int {
	if v < ct.MinValue() {
		return ct.MinValue()
	}
	if v > ct.MaxValue() {
		return ct.MaxValue()
	}
	return v
}

// HandleBrightnessChanged recomputes the colour temperature for the current
// brightness. The host app calls this when brightness changes (warm-on-dim).
// No-op when AL is inactive.
func (c *Controller) HandleBrightnessChanged() {
	if c.IsActive() {
		c.tick()
	}
}

// Serialize returns a JSON blob of the active transition, or ok=false if AL is
// inactive. The host app persists this (e.g. in the HAP store) and passes it to
// Restore on startup.
func (c *Controller) Serialize() ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil {
		return nil, false
	}
	b, err := json.Marshal(c.active)
	if err != nil {
		return nil, false
	}
	return b, true
}

// Restore re-activates a transition previously returned by Serialize and resumes
// ticking. A nil/empty blob is a no-op.
func (c *Controller) Restore(blob []byte) error {
	if len(blob) == 0 {
		return nil
	}
	var at activeTransition
	if err := json.Unmarshal(blob, &at); err != nil {
		return err
	}
	c.mu.Lock()
	c.active = &at
	c.mu.Unlock()
	c.count.SetValue(1)
	c.tick()
	return nil
}

// readResponse mirrors the UPDATE configuration shape, wrapped in tag 1.
type readResponse struct {
	Config readConfig `tlv8:"1"`
}

type readConfig struct {
	IID                     uint64               `tlv8:"1"`
	Parameters              transitionParameters `tlv8:"2"`
	Unknown3                byte                 `tlv8:"3"`
	Curve                   curveConfig          `tlv8:"5"`
	UpdateInterval          uint16               `tlv8:"6"`
	NotifyIntervalThreshold uint32               `tlv8:"8"`
}

func (c *Controller) buildControlReadValue() ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil {
		return []byte{}, nil
	}
	at := c.active

	entries := make([]curveEntryTLV, len(at.Curve))
	for i, p := range at.Curve {
		entries[i] = curveEntryTLV{
			AdjustmentFactor: float32(p.AdjustmentFactor),
			Temperature:      float32(p.Temperature),
			TransitionOffset: uint32(p.TransitionTime),
			Duration:         uint32(p.Duration),
		}
	}

	return tlv8.Marshal(readResponse{Config: readConfig{
		IID: at.IID,
		Parameters: transitionParameters{
			TransitionID: at.TransitionID,
			StartTime:    at.StartTimeBuf,
			Unknown3:     at.Unknown3,
		},
		Unknown3: 1,
		Curve: curveConfig{
			Entries:         entries,
			AdjustmentIID:   at.BrightnessIID,
			MultiplierRange: multiplierRange{Min: uint32(at.Range.Min), Max: uint32(at.Range.Max)},
		},
		UpdateInterval:          uint16(at.UpdateInterval.Milliseconds()),
		NotifyIntervalThreshold: uint32(at.NotifyThreshold.Milliseconds()),
	}})
}

// EnableForTest enables a flat-temperature Adaptive Lighting transition that
// holds at temp mired (independent of brightness). It exists so other packages
// can exercise the controller without constructing a full TLV transition-control
// payload. Test-only; not used by production code paths.
func EnableForTest(c *Controller, ctIID, brightIID uint64, temp float32) {
	c.enable(valueTransitionConfig{
		IID:     ctIID,
		Enabled: 1,
		Parameters: transitionParameters{
			TransitionID: make([]byte, 16),
			StartTime:    make([]byte, 8),
		},
		Curve: curveConfig{
			Entries: []curveEntryTLV{
				{AdjustmentFactor: 0, Temperature: temp, TransitionOffset: 0},
				{AdjustmentFactor: 0, Temperature: temp, TransitionOffset: 3600000},
			},
			AdjustmentIID:   brightIID,
			MultiplierRange: multiplierRange{Min: 10, Max: 100},
		},
		UpdateInterval:          60000,
		NotifyIntervalThreshold: 600000,
	})
}
