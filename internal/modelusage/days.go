package modelusage

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	// RetentionDays is how many calendar days of counters each key keeps, today included.
	RetentionDays = 400
	dayLayout     = time.DateOnly
)

// dayCounters is one calendar day in the aggregator's zone; YYYY-MM-DD labels sort chronologically.
type dayCounters struct {
	Day string `json:"day"`
	Counters
}

// dayOf is the calendar day a bucket starts on, the rule RangeToday uses, so a day's sum equals that day's range.
func dayOf(bucketID int64, loc *time.Location) string {
	return time.Unix(bucketID*BucketSeconds, 0).In(loc).Format(dayLayout)
}

// firstKeptDay is the oldest day retention keeps at now.
func firstKeptDay(now time.Time) string {
	return now.AddDate(0, 0, 1-RetentionDays).Format(dayLayout)
}

func (s *series) addDay(day string, c Counters) {
	i, found := slices.BinarySearchFunc(s.days, day, func(d dayCounters, day string) int { return strings.Compare(d.Day, day) })
	if !found {
		s.days = slices.Insert(s.days, i, dayCounters{Day: day})
	}
	s.days[i].add(c)
}

func (s *series) pruneDays(firstKept string) {
	s.days = slices.DeleteFunc(s.days, func(d dayCounters) bool { return d.Day < firstKept })
}

// noteNodeLocked keeps the earliest day a request named a node.
func (a *Aggregator) noteNodeLocked(day string) {
	if a.nodeSince == "" || day < a.nodeSince {
		a.nodeSince = day
	}
}

// acceptNodeLocked returns node, or the empty node when node is new and maxNodes names are already accepted.
func (a *Aggregator) acceptNodeLocked(node string) string {
	if _, ok := a.nodes[node]; ok || node == "" {
		return node
	}
	if len(a.nodes) >= maxNodes {
		return ""
	}
	a.nodes[node] = struct{}{}
	return node
}

// SeriesBucket is the length of one point of a usage series.
type SeriesBucket string

const (
	SeriesDay  SeriesBucket = "day"
	SeriesHour SeriesBucket = "hour"
)

// SeriesQuery is a validated request for the days From to To, both inclusive.
type SeriesQuery struct {
	From   string
	To     string
	Bucket SeriesBucket
}

// ParseSeriesQuery validates the query values; an empty bucket means SeriesDay.
func ParseSeriesQuery(from, to, bucket string) (SeriesQuery, error) {
	q := SeriesQuery{From: from, To: to, Bucket: SeriesBucket(bucket)}
	switch q.Bucket {
	case "":
		q.Bucket = SeriesDay
	case SeriesDay, SeriesHour:
	default:
		return SeriesQuery{}, fmt.Errorf("invalid bucket %q: want day or hour", bucket)
	}
	first, errFrom := time.Parse(dayLayout, from)
	if errFrom != nil {
		return SeriesQuery{}, fmt.Errorf("invalid from %q: want YYYY-MM-DD", from)
	}
	last, errTo := time.Parse(dayLayout, to)
	if errTo != nil {
		return SeriesQuery{}, fmt.Errorf("invalid to %q: want YYYY-MM-DD", to)
	}
	if last.Before(first) {
		return SeriesQuery{}, fmt.Errorf("to %s is before from %s", to, from)
	}
	if last.After(first.AddDate(0, 0, RetentionDays-1)) {
		return SeriesQuery{}, fmt.Errorf("range %s to %s is longer than %d days", from, to, RetentionDays)
	}
	return q, nil
}

// SeriesRow is one key's usage in one point.
type SeriesRow struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Subagent bool   `json:"subagent"`
	// Node is empty for requests that named none.
	Node string `json:"node"`
	Counters
	// CostPartial shadows the embedded field, which JSON leaves out when false.
	CostPartial bool `json:"cost_partial"`
}

// SeriesPoint is one day (YYYY-MM-DD) or hour (RFC 3339) with usage.
type SeriesPoint struct {
	Start string      `json:"start"`
	Rows  []SeriesRow `json:"rows"`
}

// UsageSeries is the payload of the usage series endpoint.
type UsageSeries struct {
	Bucket   SeriesBucket `json:"bucket"`
	Timezone string       `json:"timezone"`
	From     string       `json:"from"`
	To       string       `json:"to"`
	// FirstDay is the earliest day with a counter, absent before any usage.
	FirstDay string `json:"first_day,omitempty"`
	// NodeSince is the first day a request named a node, absent before one did.
	NodeSince   string        `json:"node_since,omitempty"`
	GeneratedAt string        `json:"generated_at"`
	Points      []SeriesPoint `json:"points"`
}

// pointStart orders points by instant: hour labels repeat their wall time when DST ends.
type pointStart struct {
	unix  int64
	label string
}

// Series returns the usage per day or hour and key, points and rows in ascending order.
// Hours reach only as far back as the 10-minute buckets; an older From is clamped to their first day.
func (a *Aggregator) Series(q SeriesQuery) UsageSeries {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	loc := now.Location()
	currentID := coreauth.RecentRequestBucketID(now)
	firstID := currentID - RetentionBuckets + 1
	if q.Bucket == SeriesHour {
		q.From = max(q.From, dayOf(firstID, loc))
	}
	out := UsageSeries{
		Bucket: q.Bucket, Timezone: zoneName(loc), From: q.From, To: q.To,
		NodeSince: a.nodeSince, GeneratedAt: now.Format(time.RFC3339), Points: []SeriesPoint{},
	}

	points := map[pointStart]map[Key]Counters{}
	count := func(start pointStart, key Key, c Counters) {
		if points[start] == nil {
			points[start] = map[Key]Counters{}
		}
		sum := points[start][key]
		sum.add(c)
		points[start][key] = sum
	}
	firstKept := firstKeptDay(now)
	for key, s := range a.series {
		s.pruneDays(firstKept)
		if len(s.days) > 0 && (out.FirstDay == "" || s.days[0].Day < out.FirstDay) {
			out.FirstDay = s.days[0].Day
		}
		if q.Bucket == SeriesHour {
			for _, b := range s.buckets {
				if day := dayOf(b.ID, loc); b.ID >= firstID && b.ID <= currentID && day >= q.From && day <= q.To {
					count(hourOf(b.ID, loc), key, b.Counters)
				}
			}
			continue
		}
		for _, d := range s.days {
			if d.Day >= q.From && d.Day <= q.To {
				count(pointStart{label: d.Day}, key, d.Counters)
			}
		}
	}

	starts := slices.SortedFunc(maps.Keys(points), func(x, y pointStart) int {
		return cmp.Or(cmp.Compare(x.unix, y.unix), cmp.Compare(x.label, y.label))
	})
	for _, start := range starts {
		point := SeriesPoint{Start: start.label}
		for key, c := range points[start] {
			point.Rows = append(point.Rows, SeriesRow{
				Provider: key.Provider, Model: key.Model, Subagent: key.Subagent, Node: key.Node,
				Counters: c, CostPartial: c.CostPartial,
			})
		}
		slices.SortFunc(point.Rows, compareSeriesRows)
		out.Points = append(out.Points, point)
	}
	return out
}

// hourOf is the local clock hour a bucket starts in; zone offsets are not always whole hours.
func hourOf(bucketID int64, loc *time.Location) pointStart {
	t := time.Unix(bucketID*BucketSeconds, 0).In(loc)
	t = t.Add(-time.Duration(t.Minute())*time.Minute - time.Duration(t.Second())*time.Second)
	return pointStart{unix: t.Unix(), label: t.Format(time.RFC3339)}
}

func compareSeriesRows(x, y SeriesRow) int {
	subagent := 0
	if x.Subagent != y.Subagent {
		subagent = -1
		if x.Subagent {
			subagent = 1
		}
	}
	return cmp.Or(cmp.Compare(x.Provider, y.Provider), cmp.Compare(x.Model, y.Model), subagent, cmp.Compare(x.Node, y.Node))
}
