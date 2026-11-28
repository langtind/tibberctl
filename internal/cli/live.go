package cli

import (
	"context"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/langtind/ctlkit"

	"github.com/langtind/tibberctl/internal/tibber"
)

const liveHelp = `Streams the readings of the home's live meter, such as a Tibber Pulse, every few seconds, and stops after --duration. --duration 0 runs until Ctrl-C.

A change in power of --step watts or more from one reading to the next is marked as a step, with the phase whose current moved the most. Turn a device on and off and look for the step to see what it draws and which phase it is on.

Without --json each reading is printed as it comes, and a summary follows at the end. With --json nothing is printed until the end, and then one document with every reading.

When the connection breaks, live connects again up to three times.`

const (
	defaultLiveDuration = "1m"
	defaultStep         = 300
	reconnects          = 3
)

// liveStep is a change in power between two readings.
type liveStep struct {
	At string `json:"at"`
	// From and To are the power before and after, in W, and Change the
	// difference.
	From   float64 `json:"from"`
	To     float64 `json:"to"`
	Change float64 `json:"change"`
	// Phase is the phase whose current moved the most, and CurrentChange how
	// much, in A. They are empty when the meter does not report currents.
	Phase         string   `json:"phase,omitempty"`
	CurrentChange *float64 `json:"currentChange,omitempty"`
}

// liveReport is what live prints at the end.
type liveReport struct {
	Home     string `json:"home"`
	HomeID   string `json:"homeId"`
	TimeZone string `json:"timeZone"`
	// First and Last are the times of the first and the last reading.
	First    string `json:"first,omitempty"`
	Last     string `json:"last,omitempty"`
	Readings int    `json:"readings"`
	// MinPower, AveragePower and MaxPower are in W, over the readings.
	MinPower     *float64 `json:"minPower"`
	AveragePower *float64 `json:"averagePower"`
	MaxPower     *float64 `json:"maxPower"`
	// Step is the threshold in W, and Steps the changes that reached it.
	Step       int                  `json:"step"`
	Steps      []liveStep           `json:"steps"`
	Reconnects int                  `json:"reconnects"`
	Items      []tibber.Measurement `json:"items"`

	sum  float64
	prev *tibber.Measurement
}

// add counts one reading in, and returns the step it makes, if any.
func (r *liveReport) add(m tibber.Measurement, zone *time.Location) *liveStep {
	at := localTimestamp(m.Timestamp, zone)
	if r.First == "" {
		r.First = at
	}
	r.Last = at
	r.Readings++
	r.Items = append(r.Items, m)
	r.sum += m.Power
	if r.MinPower == nil || m.Power < *r.MinPower {
		r.MinPower = ptr(m.Power)
	}
	if r.MaxPower == nil || m.Power > *r.MaxPower {
		r.MaxPower = ptr(m.Power)
	}
	r.AveragePower = ptr(r.sum / float64(r.Readings))

	prev := r.prev
	r.prev = &m
	if prev == nil || math.Abs(m.Power-prev.Power) < float64(r.Step) {
		return nil
	}
	s := liveStep{At: at, From: prev.Power, To: m.Power, Change: m.Power - prev.Power}
	s.Phase, s.CurrentChange = movedPhase(*prev, m, s.Change)
	r.Steps = append(r.Steps, s)
	return &s
}

// movedPhase is the phase whose current changed the most in the direction
// the power changed.
func movedPhase(before, after tibber.Measurement, change float64) (string, *float64) {
	phases := []struct {
		name          string
		before, after *float64
	}{{"L1", before.CurrentL1, after.CurrentL1}, {"L2", before.CurrentL2, after.CurrentL2}, {"L3", before.CurrentL3, after.CurrentL3}}
	best, bestDelta := "", 0.0
	for _, p := range phases {
		if p.before == nil || p.after == nil {
			continue
		}
		delta := *p.after - *p.before
		if delta*change > 0 && math.Abs(delta) > math.Abs(bestDelta) {
			best, bestDelta = p.name, delta
		}
	}
	if best == "" {
		return "", nil
	}
	return best, ptr(bestDelta)
}

func (a *App) live(ctx context.Context, c *ctlkit.Call) error {
	duration, err := time.ParseDuration(strings.TrimSpace(c.String("duration")))
	if c.String("duration") == "0" {
		duration, err = 0, nil
	}
	if err != nil || duration < 0 {
		return ctlkit.Usagef("--duration takes a length such as 90s, 5m or 1h, or 0 to run until stopped, not %q", c.String("duration"))
	}
	step := c.Int("step")
	if step < 1 {
		return ctlkit.Usagef("--step takes a number of watts from 1, not %d", step)
	}
	if err := a.authorize(ctx); err != nil {
		return err
	}
	home, zone, err := a.pickHome(ctx, c)
	if err != nil {
		return err
	}
	if !home.RealTime {
		return ctlkit.NotFoundf("%s has no live meter", home.Name()).
			WithHint(`live needs a Tibber Pulse or another live meter, which "%s homes" shows as "Live meter: yes". "%s usage" has the hourly consumption.`, Name, Name)
	}

	if duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, duration)
		defer cancel()
	}
	report := liveReport{Home: home.Name(), HomeID: home.ID, TimeZone: zone.String(), Step: step, Steps: []liveStep{}, Items: []tibber.Measurement{}}
	stream := !c.Bool("json")
	if stream {
		fmt.Fprintf(c.Stdout, "# Live at %s\n\n", oneLine(home.Name()))
		if duration > 0 {
			c.Note("Stops after %s, or on Ctrl-C.", duration)
		} else {
			c.Note("Runs until Ctrl-C.")
		}
	}
	each := func(m tibber.Measurement) error {
		s := report.add(m, zone)
		if stream {
			renderReading(c.Stdout, m, s, zone)
		}
		return nil
	}

	for attempt := 0; ; attempt++ {
		err = a.Client.Live(ctx, home.ID, each)
		if err == nil || ctx.Err() != nil {
			break
		}
		if ctlkit.KindOf(err) != ctlkit.KindUnavailable || attempt == reconnects {
			return err
		}
		wait := time.Duration(5<<attempt) * time.Second
		c.Note("%v. Connects again in %s.", err, wait)
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		if ctx.Err() != nil {
			break
		}
		report.Reconnects++
	}
	return c.Print(report, func(w io.Writer) { renderLiveSummary(w, report) })
}

func renderReading(w io.Writer, m tibber.Measurement, s *liveStep, zone *time.Location) {
	line := fmt.Sprintf("- %s  %5.0f W", readingClock(m.Timestamp, zone), m.Power)
	for _, p := range []struct {
		name  string
		value *float64
	}{{"L1", m.CurrentL1}, {"L2", m.CurrentL2}, {"L3", m.CurrentL3}} {
		if p.value != nil {
			line += fmt.Sprintf("  %s %.1f A", p.name, *p.value)
		}
	}
	if s != nil {
		line += "  step " + describeStep(*s)
	}
	fmt.Fprintln(w, line)
}

func renderLiveSummary(w io.Writer, r liveReport) {
	fmt.Fprintln(w, "\n## Summary")
	fmt.Fprintln(w)
	if r.Readings == 0 {
		fmt.Fprintln(w, "No readings came in. Pulse may be offline: check it in the Tibber app.")
		return
	}
	fmt.Fprintf(w, "Readings: %d, from %s to %s\n", r.Readings, clockOf(r.First), clockOf(r.Last))
	fmt.Fprintf(w, "Power: lowest %.0f W, average %.0f W, highest %.0f W\n", *r.MinPower, *r.AveragePower, *r.MaxPower)
	if r.Reconnects > 0 {
		fmt.Fprintf(w, "Reconnects: %d\n", r.Reconnects)
	}
	if len(r.Steps) == 0 {
		fmt.Fprintf(w, "Steps of %d W or more: none\n", r.Step)
		return
	}
	fmt.Fprintf(w, "Steps of %d W or more: %d\n\n", r.Step, len(r.Steps))
	for _, s := range r.Steps {
		fmt.Fprintf(w, "- %s  %s\n", clockOf(s.At), describeStep(s))
	}
}

func describeStep(s liveStep) string {
	text := fmt.Sprintf("%+.0f W (%.0f to %.0f)", s.Change, s.From, s.To)
	if s.Phase != "" && s.CurrentChange != nil {
		text += fmt.Sprintf(", most on %s (%+.1f A)", s.Phase, *s.CurrentChange)
	}
	return text
}

// localTimestamp is a reading's time in the home's time zone, or the text
// as it came when it is not a time.
func localTimestamp(text string, zone *time.Location) string {
	t := ctlkit.LocalTime(text, zone)
	if t.IsZero() {
		return text
	}
	return t.In(zone).Format(time.RFC3339)
}

func readingClock(text string, zone *time.Location) string {
	return clockOf(localTimestamp(text, zone))
}

// clockOf is the time of day of an RFC 3339 time.
func clockOf(text string) string {
	t, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return oneLine(text)
	}
	return t.Format("15:04:05")
}

func ptr(v float64) *float64 { return &v }
