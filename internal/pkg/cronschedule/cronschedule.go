// Package cronschedule parses workflow cron schedules and computes their
// next occurrence.
//
// A schedule is a standard five-field cron expression (minute, hour,
// day-of-month, month, day-of-week) or one of the descriptors @yearly,
// @annually, @monthly, @weekly, @daily, @midnight and @hourly, evaluated in
// an IANA timezone. Lists, ranges, steps and month/weekday names are
// supported, with the usual cron day-of-month/day-of-week OR semantics when
// both fields are restricted. Seconds fields, @every, TZ=/CRON_TZ=
// prefixes, "?" placeholders and signed numbers are rejected: the timezone
// is a separate, explicit input. Expressions that can never occur (for
// example February 30) are rejected by Parse.
//
// Next returns the first occurrence strictly after a reference time. Wall
// clock times that fall in a daylight-saving gap do not occur that day;
// ambiguous wall clock times during fall-back occur once, at their first
// (earlier) instant, regardless of where the reference time sits. Missed
// occurrences are the caller's concern: scheduling sites anchor the
// reference time so missed runs coalesce instead of bursting.
package cronschedule

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxExpressionLength bounds stored cron expressions.
	MaxExpressionLength = 256
	// MaxTimezoneLength bounds stored timezone names.
	MaxTimezoneLength = 64
	// DefaultTimezone applies when no timezone is supplied.
	DefaultTimezone = "UTC"
	// MaxStep bounds step values, matching the dashboard parser.
	MaxStep = 10000
)

// nextHorizonYears bounds the search for an occurrence. The longest gap
// between occurrences of a valid schedule is the eight years between leap
// days across a non-leap century year (2096 to 2104); twenty years leaves
// ample room for a daylight-saving gap to also swallow an occurrence.
const nextHorizonYears = 20

var descriptors = map[string]string{
	"@yearly":   "0 0 1 1 *",
	"@annually": "0 0 1 1 *",
	"@monthly":  "0 0 1 * *",
	"@weekly":   "0 0 * * 0",
	"@daily":    "0 0 * * *",
	"@midnight": "0 0 * * *",
	"@hourly":   "0 * * * *",
}

type fieldSpec struct {
	name  string
	min   int
	max   int
	names map[string]int
}

var monthNames = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

var weekdayNames = map[string]int{
	"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
}

// Field indexes, in cron expression order.
const (
	minuteField = iota
	hourField
	dayOfMonthField
	monthField
	dayOfWeekField
)

var fieldSpecs = []fieldSpec{
	{name: "minute", min: 0, max: 59},
	{name: "hour", min: 0, max: 23},
	{name: "day-of-month", min: 1, max: 31},
	{name: "month", min: 1, max: 12, names: monthNames},
	{name: "day-of-week", min: 0, max: 6, names: weekdayNames},
}

// parsedField is one cron field expanded to its value set. star reports
// whether the field carries the cron star bit (a bare "*" or "*/1" item),
// which decides the day-of-month/day-of-week AND/OR rule.
type parsedField struct {
	values []int
	star   bool
}

// Schedule is a parsed, normalized cron schedule.
type Schedule struct {
	expression string
	canonical  string
	timezone   string
	location   *time.Location
	fields     []parsedField
}

// Parse validates and normalizes a cron expression and timezone. The
// expression is trimmed with internal whitespace collapsed to single spaces;
// an empty timezone becomes UTC. The timezone must be a valid IANA name and
// is canonicalized through the IANA alias links (for example Etc/UTC and
// US/Eastern become UTC and America/New_York); host-dependent names such as
// "Local" are rejected. An expression with no occurrence within the search
// horizon (for example February 30) is rejected.
func Parse(expression, timezone string) (*Schedule, error) {
	return parse(expression, timezone, true)
}

// parse is Parse with optional occurrence checking. Canonicalization and
// NextAfter skip the from-now check: NextAfter anchors on its own
// reference time, and a stored schedule must stay comparable even if it
// can no longer occur.
func parse(expression, timezone string, checkOccurrence bool) (*Schedule, error) {
	normalized := strings.Join(strings.Fields(expression), " ")
	if normalized == "" {
		return nil, fmt.Errorf("cron expression is required")
	}
	if len(normalized) > MaxExpressionLength {
		return nil, fmt.Errorf("cron expression exceeds %d characters", MaxExpressionLength)
	}
	upper := strings.ToUpper(normalized)
	if strings.HasPrefix(upper, "TZ=") || strings.HasPrefix(upper, "CRON_TZ=") {
		return nil, fmt.Errorf("cron expression must not contain a TZ= or CRON_TZ= prefix; use the timezone field")
	}
	if strings.HasPrefix(upper, "@EVERY") {
		return nil, fmt.Errorf("@every is not supported; use a five-field cron expression or a descriptor such as @daily")
	}

	expanded := normalized
	if strings.HasPrefix(normalized, "@") {
		descriptor, ok := descriptors[normalized]
		if !ok {
			return nil, fmt.Errorf("invalid cron expression %q: unrecognized descriptor", normalized)
		}
		expanded = descriptor
	}
	fields := strings.Fields(expanded)
	if len(fields) != len(fieldSpecs) {
		return nil, fmt.Errorf("cron expression must have exactly five fields (minute hour day-of-month month day-of-week)")
	}
	parsed := make([]parsedField, len(fields))
	for i, field := range fields {
		fieldValues, err := parseField(field, fieldSpecs[i])
		if err != nil {
			return nil, fmt.Errorf("invalid cron expression %q: %w", normalized, err)
		}
		parsed[i] = fieldValues
	}

	zone, location, err := canonicalTimezone(timezone)
	if err != nil {
		return nil, err
	}

	schedule := &Schedule{
		expression: normalized,
		canonical:  canonicalExpression(parsed),
		timezone:   zone,
		location:   location,
		fields:     parsed,
	}
	if checkOccurrence && schedule.Next(time.Now()).IsZero() {
		return nil, fmt.Errorf("cron expression %q has no occurrence; check the day-of-month and month fields", normalized)
	}
	return schedule, nil
}

// parseField validates one cron field token by token, mirroring the
// dashboard parser, and expands it to its sorted value set. Validating
// here keeps extra syntax other cron parsers accept ("?", "+5", empty
// list items, "*-5", unbounded steps) out of the stored contract.
func parseField(field string, spec fieldSpec) (parsedField, error) {
	seen := make(map[int]bool)
	star := false
	for _, item := range strings.Split(field, ",") {
		if item == "" {
			return parsedField{}, fmt.Errorf("empty item in %s field %q", spec.name, field)
		}
		rangePart, stepPart, hasStep := strings.Cut(item, "/")
		step := 1
		if hasStep {
			parsedStep, err := parseStep(stepPart)
			if err != nil {
				return parsedField{}, fmt.Errorf("invalid step in %s field %q: %w", spec.name, field, err)
			}
			step = parsedStep
		}

		var low, high int
		switch {
		case rangePart == "*":
			low, high = spec.min, spec.max
			if step == 1 {
				star = true
			}
		case strings.Contains(rangePart, "-"):
			lowToken, highToken, _ := strings.Cut(rangePart, "-")
			parsedLow, err := parseFieldValue(lowToken, spec)
			if err != nil {
				return parsedField{}, err
			}
			parsedHigh, err := parseFieldValue(highToken, spec)
			if err != nil {
				return parsedField{}, err
			}
			if parsedLow > parsedHigh {
				return parsedField{}, fmt.Errorf("beginning of range (%d) beyond end of range (%d) in %s field %q", parsedLow, parsedHigh, spec.name, field)
			}
			low, high = parsedLow, parsedHigh
		default:
			value, err := parseFieldValue(rangePart, spec)
			if err != nil {
				return parsedField{}, err
			}
			low = value
			// "2/3" means every 3 starting at 2, as in standard cron.
			high = value
			if hasStep {
				high = spec.max
			}
		}
		for value := low; value <= high; value += step {
			seen[value] = true
		}
	}

	values := make([]int, 0, len(seen))
	for value := range seen {
		values = append(values, value)
	}
	sort.Ints(values)
	return parsedField{values: values, star: star}, nil
}

// parseFieldValue parses a single unsigned number or field name within
// the field bounds. Signed numbers, "?" and names in numeric fields are
// rejected.
func parseFieldValue(token string, spec fieldSpec) (int, error) {
	if spec.names != nil {
		if value, ok := spec.names[strings.ToLower(token)]; ok {
			return value, nil
		}
	}
	if !isDigits(token) {
		return 0, fmt.Errorf("invalid %s value %q", spec.name, token)
	}
	value, err := strconv.Atoi(token)
	if err != nil || value < spec.min || value > spec.max {
		return 0, fmt.Errorf("%s value %q out of range (%d-%d)", spec.name, token, spec.min, spec.max)
	}
	return value, nil
}

func parseStep(token string) (int, error) {
	if !isDigits(token) {
		return 0, fmt.Errorf("step %q is not a positive number", token)
	}
	// Compare on the zero-stripped form so long digit strings cannot
	// overflow before the bound is checked.
	trimmed := strings.TrimLeft(token, "0")
	if trimmed == "" {
		return 0, fmt.Errorf("step of range should be a positive number")
	}
	if len(trimmed) > len(strconv.Itoa(MaxStep)) {
		return 0, fmt.Errorf("step %q exceeds %d", token, MaxStep)
	}
	step, err := strconv.Atoi(trimmed)
	if err != nil || step > MaxStep {
		return 0, fmt.Errorf("step %q exceeds %d", token, MaxStep)
	}
	return step, nil
}

func isDigits(token string) bool {
	if token == "" {
		return false
	}
	for _, r := range token {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// canonicalExpression renders parsed fields as sorted value sets so that
// respellings expanding to the same field value sets (@daily vs
// "0 0 * * *", MON vs 1, leading zeros, reordered lists) compare equal.
// The day-of-month and day-of-week star flags are preserved because they
// switch the day rule between AND and OR: "0 0 1-31 * 1" (restricted,
// every day) differs from "0 0 * * 1" (Mondays), while "*/1" and "*"
// carry the same star bit and values. Semantically equal schedules whose
// expanded sets or star flags differ (for example "0 0 1-31 * *" vs
// "0 0 * * *", both daily) therefore compare distinct; see
// Schedule.Canonical.
func canonicalExpression(fields []parsedField) string {
	parts := make([]string, len(fields))
	for i, field := range fields {
		values := make([]string, len(field.values))
		for j, value := range field.values {
			values[j] = strconv.Itoa(value)
		}
		parts[i] = strings.Join(values, ",")
		if i == dayOfMonthField || i == dayOfWeekField {
			if field.star {
				parts[i] += ":star"
			} else {
				parts[i] += ":restricted"
			}
		}
	}
	return strings.Join(parts, " ")
}

// utcAliases are the IANA link targets that denote UTC itself; alias
// resolution lands on one of them (GMT, UCT, Universal and Zulu resolve
// through the alias table first), and they canonicalize to "UTC".
var utcAliases = map[string]bool{
	"Etc/UTC": true, //nolint:goconst // Zone name data; other occurrences are the generated alias table.
	"Etc/GMT": true, //nolint:goconst // Zone name data; other occurrences are the generated alias table.
}

// hostTimezones depend on the host or carry no schedule meaning and are
// rejected in any letter case.
var hostTimezones = map[string]bool{
	"factory":    true,
	"local":      true,
	"localtime":  true,
	"posixrules": true,
}

// validTimezoneSpelling rejects path spellings such as "./UTC",
// "Etc//UTC" and "America/./New_York": time.LoadLocation resolves them
// through the zoneinfo directory, but they are not IANA names (which
// contain no dots or empty segments) and would be stored
// non-canonically, breaking equality with the plain spelling. The
// zoneinfo "posix/" and "right/" directory prefixes are likewise not
// IANA names: "posix/" duplicates the plain tree under a non-canonical
// spelling, and "right/" is the leap-second variant, whose instants
// differ from the plain zone.
func validTimezoneSpelling(zone string) bool {
	segments := strings.Split(zone, "/")
	if strings.EqualFold(segments[0], "posix") || strings.EqualFold(segments[0], "right") {
		return false
	}
	for _, segment := range segments {
		if segment == "" || strings.Contains(segment, ".") {
			return false
		}
	}
	return true
}

// canonicalTimezone validates a timezone name and resolves IANA aliases to
// the canonical zone name that gets stored, so equivalent inputs (empty,
// UTC, Etc/UTC) store and compare identically.
func canonicalTimezone(timezone string) (string, *time.Location, error) {
	zone := strings.TrimSpace(timezone)
	if zone == "" {
		zone = DefaultTimezone
	}
	if len(zone) > MaxTimezoneLength {
		return "", nil, fmt.Errorf("timezone exceeds %d characters", MaxTimezoneLength)
	}
	if hostTimezones[strings.ToLower(zone)] {
		return "", nil, fmt.Errorf("timezone %q is not allowed; use an IANA timezone name such as UTC", timezone)
	}
	if !validTimezoneSpelling(zone) {
		return "", nil, fmt.Errorf("invalid timezone %q", timezone)
	}

	canonical := zone
	seen := make(map[string]bool)
	for {
		target, isAlias := timezoneAliases[canonical]
		if !isAlias || seen[canonical] {
			break
		}
		seen[canonical] = true
		canonical = target
	}
	if utcAliases[canonical] || canonical == DefaultTimezone {
		canonical = DefaultTimezone
	}
	// No second length check: canonical is the bounded input, UTC, or an
	// alias target from the generated table (all well under the bound).
	location, err := time.LoadLocation(canonical)
	if err != nil {
		return "", nil, fmt.Errorf("invalid timezone %q", timezone)
	}
	return canonical, location, nil
}

// Expression returns the normalized cron expression as supplied (a
// descriptor stays a descriptor).
func (s *Schedule) Expression() string {
	return s.expression
}

// Timezone returns the canonical IANA timezone name; it is never empty.
func (s *Schedule) Timezone() string {
	return s.timezone
}

// Canonical returns a form in which equivalent spellings of the same
// fields compare equal: descriptors expanded, names and leading zeros
// resolved to sorted value sets, day-field star flags preserved, and the
// timezone canonicalized. Equal canonical forms always denote the same
// schedule, but the converse does not hold: the comparison is
// conservative, so semantically equal schedules whose expanded field
// value sets or day-field star flags differ compare distinct (for
// example "0 0 1-31 * *" and "0 0 * * *" both run daily, yet their
// day-of-month star flags differ). Callers must therefore treat distinct
// canonical forms as "possibly changed", never as proof the schedules
// differ. It is for equality checks (idempotency hashes, change
// detection), not for display or storage.
func (s *Schedule) Canonical() string {
	return s.canonical + " @ " + s.timezone
}

// Canonical parses a schedule without the occurrence check and returns
// its canonical form; see Schedule.Canonical.
func Canonical(expression, timezone string) (string, error) {
	schedule, err := parse(expression, timezone, false)
	if err != nil {
		return "", err
	}
	return schedule.Canonical(), nil
}

// Next returns the first occurrence strictly after after, in UTC, or the
// zero time when the schedule has no occurrence within the search
// horizon.
//
// The search walks wall-clock dates in the schedule's timezone, starting
// at the reference time's local date, and within each matching date the
// sorted hour/minute combinations. Each wall time is converted to its
// first instant (see firstInstant): wall times in a daylight-saving gap
// have no instant and are skipped that day, and ambiguous wall times
// during fall-back resolve to their earlier instant only, so they run
// once even when the reference time sits inside the repeated hour. The
// first instant strictly after after wins. Walking wall dates instead
// of instants keeps sub-hour and multi-hour shifts (Lord Howe, Chatham,
// Troll), midnight transitions (Beirut, Cairo) and full-day skips
// (Pacific/Apia in 2011) correct, where instant-stepping searches return
// past, non-matching or second-fold occurrences or never terminate.
func (s *Schedule) Next(after time.Time) time.Time {
	reference := after.In(s.location)
	// Wall dates are carried in UTC containers so AddDate steps calendar
	// days without timezone interference.
	start := time.Date(reference.Year(), reference.Month(), reference.Day(), 0, 0, 0, 0, time.UTC)
	horizon := start.AddDate(nextHorizonYears, 0, 0)
	for date := start; !date.After(horizon); date = date.AddDate(0, 0, 1) {
		if !s.matchesDate(date) {
			continue
		}
		for _, hour := range s.fields[hourField].values {
			for _, minute := range s.fields[minuteField].values {
				wall := time.Date(date.Year(), date.Month(), date.Day(), hour, minute, 0, 0, time.UTC)
				instant, ok := firstInstant(wall, s.location)
				if ok && instant.After(after) {
					return instant.UTC()
				}
			}
		}
	}
	return time.Time{}
}

// matchesDate reports whether a wall date (carried in a UTC container)
// matches the month, day-of-month and day-of-week fields. When either
// day field carries the star bit both must match (the star field matches
// every day, so the restricted field decides); when both are restricted
// either may match, per standard cron semantics.
func (s *Schedule) matchesDate(date time.Time) bool {
	if !containsValue(s.fields[monthField].values, int(date.Month())) {
		return false
	}
	dayOfMonth := s.fields[dayOfMonthField]
	dayOfWeek := s.fields[dayOfWeekField]
	dayOfMonthMatches := containsValue(dayOfMonth.values, date.Day())
	dayOfWeekMatches := containsValue(dayOfWeek.values, int(date.Weekday()))
	if dayOfMonth.star || dayOfWeek.star {
		return dayOfMonthMatches && dayOfWeekMatches
	}
	return dayOfMonthMatches || dayOfWeekMatches
}

// containsValue reports whether value is in the sorted values.
func containsValue(values []int, value int) bool {
	index := sort.SearchInts(values, value)
	return index < len(values) && values[index] == value
}

// firstInstant converts a wall-clock time (carried in a UTC container)
// to the first instant at which the location's local fields equal it.
// It probes the UTC offsets in effect either side of the wall time and
// keeps every candidate instant whose local fields round-trip to the
// wall time: a wall time in a spring-forward gap (or on a skipped day)
// yields no candidate, an ambiguous fall-back wall time yields two and
// the earlier wins. Probing two days either side covers shifts up to a
// full day, such as Pacific/Apia skipping 2011-12-30.
func firstInstant(wall time.Time, location *time.Location) (time.Time, bool) {
	var earliest time.Time
	found := false
	for delta := -48 * time.Hour; delta <= 48*time.Hour; delta += 12 * time.Hour {
		_, offset := wall.Add(delta).In(location).Zone()
		candidate := wall.Add(-time.Duration(offset) * time.Second)
		if !sameWallClock(candidate.In(location), wall) {
			continue
		}
		if !found || candidate.Before(earliest) {
			earliest = candidate
			found = true
		}
	}
	return earliest, found
}

func sameWallClock(a, b time.Time) bool {
	return a.Year() == b.Year() && a.Month() == b.Month() && a.Day() == b.Day() &&
		a.Hour() == b.Hour() && a.Minute() == b.Minute() &&
		a.Second() == b.Second() && a.Nanosecond() == b.Nanosecond()
}

// NextAfter parses the schedule and returns the first occurrence strictly
// after after, in UTC. It errors when the schedule has no occurrence
// within the search horizon, so callers never format a zero time as a
// scheduled instant.
func NextAfter(expression, timezone string, after time.Time) (time.Time, error) {
	schedule, err := parse(expression, timezone, false)
	if err != nil {
		return time.Time{}, err
	}
	next := schedule.Next(after)
	if next.IsZero() {
		return time.Time{}, fmt.Errorf("cron expression %q has no occurrence after %s", schedule.expression, after.Format(time.RFC3339))
	}
	return next, nil
}
