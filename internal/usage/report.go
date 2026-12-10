package usage

import (
	"cmp"
	"slices"
	"time"
)

// Window states.
const (
	// Current is a window observed within StaleAfter whose reset time has
	// not passed.
	Current = "current"
	// Stale is a window observed earlier whose reset time has not passed.
	// Usage in a window only grows until it resets, so its figure stands
	// with its age.
	Stale = "stale"
	// Unknown is a window without a usable report, or whose reset time has
	// passed.
	Unknown = "unknown"
)

const (
	// StaleAfter is how long an observation stays current.
	StaleAfter = 15 * time.Minute
	// futureSkew tolerates observation clocks slightly ahead of this one.
	futureSkew = time.Minute
)

// harnesses and windows are the quota table's rows and columns.
var (
	harnesses = []string{Claude, Codex}
	windows   = []string{FiveHour, Week}
	vendors   = map[string]string{Claude: "Anthropic", Codex: "OpenAI"}
)

// Input is everything one report is built from.
type Input struct {
	// From and To bound the token window, end exclusive. Now judges quota.
	From, To, Now time.Time
	Records       []Record
	Observations  []Observation
	// Sources counts what the reads behind Records used and skipped.
	Sources Stats
}

// Report is a project's token usage over a window and the account's quota
// windows now.
type Report struct {
	Tokens Tokens      `json:"tokens"`
	Quota  QuotaReport `json:"quota"`
}

// Tokens are the project's tokens by vendor and model.
type Tokens struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	Counts
	Sum     int64    `json:"total"`
	Vendors []Vendor `json:"vendors"`
	Sources Stats    `json:"sources"`
}

// Vendor is one vendor's tokens and its models, most used first.
type Vendor struct {
	Name string `json:"vendor"`
	Counts
	Sum    int64   `json:"total"`
	Models []Model `json:"models"`
}

// Model is one model's tokens.
type Model struct {
	Name string `json:"model"`
	Counts
	Sum int64 `json:"total"`
}

// QuotaReport is each harness's account-wide rate-limit windows at AsOf.
type QuotaReport struct {
	AsOf time.Time `json:"as_of"`
	// Scope is always account: quota is not per project.
	Scope     string  `json:"scope"`
	Harnesses []Quota `json:"harnesses"`
}

// Quota is one harness's windows: the 5-hour window, then the week.
type Quota struct {
	Harness string        `json:"harness"`
	Windows []QuotaWindow `json:"windows"`
}

// QuotaWindow is a window's latest report. An unknown window has no figures.
type QuotaWindow struct {
	Window      string    `json:"window"`
	State       string    `json:"state"`
	UsedPercent *float64  `json:"used_percent,omitempty"`
	ResetsAt    time.Time `json:"resets_at,omitzero"`
	ObservedAt  time.Time `json:"observed_at,omitzero"`
}

// Build deduplicates the records, counts those in the window and picks
// each quota window's latest observation.
func Build(in Input) Report {
	return Report{Tokens: tokens(in), Quota: quota(in.Observations, in.Now)}
}

func tokens(in Input) Tokens {
	sources := in.Sources
	threads := map[string]bool{}
	for _, r := range in.Records {
		if r.Harness == Codex && r.ID != "" {
			threads[r.Session] = true
		}
	}
	best := map[string]Record{}
	for _, r := range in.Records {
		// A managed exec turn of a thread whose rollout was read is the
		// rollout's usage again.
		if r.Harness == Codex && r.ID == "" && threads[r.Session] {
			sources.Duplicates++
			continue
		}
		if kept, seen := best[r.Key()]; seen {
			sources.Duplicates++
			r = better(kept, r)
		}
		best[r.Key()] = r
	}
	grouped := map[string]map[string]Counts{}
	for _, r := range best {
		if r.At.Before(in.From) || !r.At.Before(in.To) {
			continue
		}
		sources.Records++
		vendor, name := vendors[r.Harness], cmp.Or(r.Model, Unknown)
		if grouped[vendor] == nil {
			grouped[vendor] = map[string]Counts{}
		}
		c := grouped[vendor][name]
		c.add(r.Counts)
		grouped[vendor][name] = c
	}
	result := Tokens{From: in.From, To: in.To, Vendors: []Vendor{}, Sources: sources}
	for vendor, models := range grouped {
		v := Vendor{Name: vendor}
		for name, c := range models {
			v.Models = append(v.Models, Model{Name: name, Counts: c, Sum: c.Total()})
			v.add(c)
		}
		slices.SortFunc(v.Models, func(a, b Model) int { return byTotal(a.Sum, b.Sum, a.Name, b.Name) })
		v.Sum = v.Total()
		result.Vendors = append(result.Vendors, v)
		result.add(v.Counts)
	}
	slices.SortFunc(result.Vendors, func(a, b Vendor) int { return byTotal(a.Sum, b.Sum, a.Name, b.Name) })
	result.Sum = result.Total()
	return result
}

func byTotal(a, b int64, aName, bName string) int {
	return cmp.Or(cmp.Compare(b, a), cmp.Compare(aName, bName))
}

func quota(observations []Observation, now time.Time) QuotaReport {
	report := QuotaReport{AsOf: now, Scope: "account", Harnesses: []Quota{}}
	for _, h := range harnesses {
		q := Quota{Harness: h}
		for _, w := range windows {
			q.Windows = append(q.Windows, latestWindow(observations, h, w, now))
		}
		report.Harnesses = append(report.Harnesses, q)
	}
	return report
}

func latestWindow(observations []Observation, harness, window string, now time.Time) QuotaWindow {
	var latest *Observation
	for i, o := range observations {
		if o.Harness != harness || o.Window != window || !o.Valid() || o.At.After(now.Add(futureSkew)) {
			continue
		}
		if latest == nil || o.At.After(latest.At) || o.At.Equal(latest.At) && o.UsedPercent > latest.UsedPercent {
			latest = &observations[i]
		}
	}
	result := QuotaWindow{Window: window, State: Unknown}
	if latest == nil || !now.Before(latest.ResetsAt) {
		return result
	}
	percent := latest.UsedPercent
	result.UsedPercent, result.ResetsAt, result.ObservedAt = &percent, latest.ResetsAt, latest.At
	result.State = Current
	if now.Sub(latest.At) > StaleAfter {
		result.State = Stale
	}
	return result
}

// Warning is a harness whose most used known window reached the threshold.
type Warning struct {
	Harness     string
	Window      string
	UsedPercent float64
	ResetsAt    time.Time
	ObservedAt  time.Time
	Stale       bool
}

// Warnings lists one row per harness with a known window at or over the
// threshold percentage, most used first. Unknown windows never warn.
func (r Report) Warnings(threshold float64) []Warning {
	var warnings []Warning
	for _, q := range r.Quota.Harnesses {
		var top *Warning
		for _, w := range q.Windows {
			if w.UsedPercent == nil || *w.UsedPercent < threshold || top != nil && *w.UsedPercent <= top.UsedPercent {
				continue
			}
			top = &Warning{Harness: q.Harness, Window: w.Window, UsedPercent: *w.UsedPercent, ResetsAt: w.ResetsAt,
				ObservedAt: w.ObservedAt, Stale: w.State == Stale}
		}
		if top != nil {
			warnings = append(warnings, *top)
		}
	}
	slices.SortStableFunc(warnings, func(a, b Warning) int {
		return cmp.Or(cmp.Compare(b.UsedPercent, a.UsedPercent), cmp.Compare(a.Harness, b.Harness))
	})
	return warnings
}
