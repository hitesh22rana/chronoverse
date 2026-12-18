// Package cronschedule parses workflow cron schedules and computes their
// next occurrence.
//
// A schedule is a standard five-field cron expression (minute, hour,
// day-of-month, month, day-of-week) or one of the descriptors @yearly,
// @annually, @monthly, @weekly, @daily, @midnight and @hourly, evaluated in
// an IANA timezone. Lists, ranges, steps and month/weekday names are
// supported, with the usual cron day-of-month/day-of-week semantics: a
// day field starting with "*" (including a stepped form such as "*/2")
// carries the star bit, and when either day field carries it both fields
// must match (the stepped set still restricts); only when both day fields
// are restricted (neither starts with "*") does either field matching
// suffice. Seconds fields, @every, TZ=/CRON_TZ=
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

// nextHorizonDays bounds the search for an occurrence. Under the
// star/AND day rule a schedule can pin a single calendar date to a single
// weekday (for example February 29 on a Sunday, "0 0 29 2 */7"), whose
// longest gap is forty years (2088 to 2128, across the non-leap century
// year 2100); sparser-looking stepped forms only add occurrences on top
// of such a singleton, so forty years is the longest date-predicate gap.
// A daylight-saving gap can also swallow an occurrence, pushing the next
// one a further gap out. Four hundred years is one full Gregorian cycle,
// so the search window contains every calendar date/weekday combination
// at least once; the day walk is bounded by the days in the selected
// months over that span. Any 400 consecutive years contain exactly 97
// leap days, hence 400*365+97 = 146097 days (an exact number of weeks).
// The count is a civil-arithmetic constant, not derived from
// time.Time.Sub: a time.Duration saturates at roughly 292 years, so
// subtracting dates 400 years apart silently yields 106751 days.
const nextHorizonDays = 146097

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
// whether the field carries the cron star bit, which decides the
// day-of-month/day-of-week AND/OR rule: following Vixie cron, a field
// whose first character is "*" carries it, including stepped forms such
// as "*/2" (whose value set still restricts matching) and lists starting
// with a star item such as "*/2,15". A star item later in a list
// ("15,*/2") does not carry it.
type parsedField struct {
	values []int
	// mask has bit v set for each value v, for O(1) matching in Next.
	mask uint64
	star bool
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
		return nil, fmt.Errorf("cron expression %q has no occurrence in timezone %s; check the scheduled time as well as the day-of-month and month fields", normalized, zone)
	}
	return schedule, nil
}

// parseField validates one cron field token by token, mirroring the
// dashboard parser, and expands it to its sorted value set. Validating
// here keeps extra syntax other cron parsers accept ("?", "+5", empty
// list items, "*-5", unbounded steps) out of the stored contract.
func parseField(field string, spec fieldSpec) (parsedField, error) {
	seen := make(map[int]bool)
	star := strings.HasPrefix(field, "*")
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
	var mask uint64
	for value := range seen {
		values = append(values, value)
		mask |= 1 << uint(value)
	}
	sort.Ints(values)
	return parsedField{values: values, mask: mask, star: star}, nil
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

// maxDayOfMonth is the largest day-of-month that exists in each month in
// some year (February counts leap years, so 29). Indexed by month-1.
var maxDayOfMonth = []int{31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}

// canonicalExpression renders the schedule's wall-clock predicate in a
// normalized form: minute, hour and month as sorted value sets (so
// respellings such as @daily vs "0 0 * * *", MON vs 1, full ranges,
// leading zeros and reordered lists compare equal), and the
// day-of-month/day-of-week predicate reduced to a representative that
// depends only on which calendar dates match:
//
//   - Day-of-month values that exist in none of the selected months are
//     dropped ("30,31" in April is "30"; "31" in April alone never
//     matches by day-of-month).
//   - In OR mode (both day fields restricted), a day-of-month set
//     covering every existing date of the selected months, or a full
//     day-of-week set, makes the day predicate unrestricted within those
//     months ("1-31 * MON" and "13 * SUN-SAT" are both daily). A
//     day-of-month set that never matches leaves the weekday predicate
//     ("31 4 MON" is Mondays in April).
//   - In AND mode (either day field carries the star bit), months in
//     which no selected day-of-month exists are dropped ("31 1,4 *" is
//     January 31), a day-of-month set covering every existing date of
//     the remaining months is rendered as the full set, and the star
//     annotation is fixed to the day-of-week side: which field carried
//     the star bit (or both, as in "*/2 * */2") does not change the
//     predicate, only the value sets do. The annotation still separates
//     AND from OR for identical value sets: "*/2 * MON" (odd-date
//     Mondays) differs from "1-31/2 * MON" (odd dates or Mondays).
//   - A day predicate that matches no date at all (AND mode with a
//     day-of-month set existing in none of the selected months, such as
//     "31 4 *" or "31 4 */2") renders as "never", whatever the time
//     fields say.
//
// Covering is judged against the selected months, so "1-29 2 *" is every
// day in February while "1-29 2,3 *" is not every day in March, and
// "1-28 2 *" misses leap day. With the timezone held fixed, two
// schedules share a canonical form exactly when their wall-clock
// predicates match the same dates and times; see Schedule.Canonical for
// the limits of that statement.
func canonicalExpression(fields []parsedField) string {
	months := fields[monthField].values
	dayOfMonth := fields[dayOfMonthField]
	dayOfWeek := fields[dayOfWeekField]
	existing := existingDayOfMonth(dayOfMonth.values, months)

	if !dayOfMonth.star && !dayOfWeek.star {
		// OR mode: either day field matching suffices.
		if len(existing) > 0 {
			if coversMonths(existing, months) || len(dayOfWeek.values) == len(fullDayOfWeek) {
				return renderCanonical(fields, fullDayOfMonth, true, months, fullDayOfWeek, true)
			}
			return renderCanonical(fields, existing, false, months, dayOfWeek.values, false)
		}
		// The day-of-month never matches, so the predicate is the
		// weekday set within the selected months: fall through to the
		// AND representative with a full day-of-month set.
		existing = fullDayOfMonth
	}

	// AND mode: both day fields must match.
	if len(existing) == 0 {
		return "never"
	}
	keptMonths := monthsWithExistingDay(existing, months)
	if coversMonths(existing, keptMonths) {
		if len(dayOfWeek.values) == len(fullDayOfWeek) {
			return renderCanonical(fields, fullDayOfMonth, true, keptMonths, fullDayOfWeek, true)
		}
		existing = fullDayOfMonth
	}
	return renderCanonical(fields, existing, false, keptMonths, dayOfWeek.values, true)
}

// fullDayOfMonth and fullDayOfWeek are the unrestricted day value sets.
// They are only read, never mutated.
var (
	fullDayOfMonth = []int{
		1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16,
		17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31,
	}
	fullDayOfWeek = []int{0, 1, 2, 3, 4, 5, 6}
)

// existingDayOfMonth drops day-of-month values that exist in none of the
// selected months.
func existingDayOfMonth(days, months []int) []int {
	existing := make([]int, 0, len(days))
	for _, day := range days {
		for _, month := range months {
			if day <= maxDayOfMonth[month-1] {
				existing = append(existing, day)
				break
			}
		}
	}
	return existing
}

// monthsWithExistingDay keeps the months in which at least one of the
// day-of-month values exists.
func monthsWithExistingDay(days, months []int) []int {
	kept := make([]int, 0, len(months))
	for _, month := range months {
		for _, day := range days {
			if day <= maxDayOfMonth[month-1] {
				kept = append(kept, month)
				break
			}
		}
	}
	return kept
}

// coversMonths reports whether the day-of-month set contains every date
// that exists in the given months.
func coversMonths(days, months []int) bool {
	for _, month := range months {
		for day := 1; day <= maxDayOfMonth[month-1]; day++ {
			if !containsValue(days, day) {
				return false
			}
		}
	}
	return true
}

// renderCanonical renders the minute/hour value sets with the normalized
// day predicate: day-of-month and day-of-week sets annotated with the
// representative star flags.
func renderCanonical(fields []parsedField, days []int, daysStar bool, months, weekdays []int, weekdaysStar bool) string {
	return strings.Join([]string{
		joinValues(fields[minuteField].values),
		joinValues(fields[hourField].values),
		joinValues(days) + starSuffix(daysStar),
		joinValues(months),
		joinValues(weekdays) + starSuffix(weekdaysStar),
	}, " ")
}

func starSuffix(star bool) string {
	if star {
		return ":star"
	}
	return ":restricted"
}

// joinValues renders a sorted value set as comma-separated decimals.
func joinValues(values []int) string {
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = strconv.Itoa(value)
	}
	return strings.Join(parts, ",")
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

// Canonical returns a form in which schedules with the same wall-clock
// predicate compare equal: descriptors expanded, names and leading zeros
// resolved to sorted value sets, the day predicate reduced to the
// calendar dates it matches (see canonicalExpression), and the timezone
// canonicalized. For a fixed canonical timezone, equal canonical forms
// denote the same wall-clock schedule and distinct forms denote
// different ones. The limits are the timezone itself, which compares by
// canonical IANA name rather than by offset rules (Europe/Paris and
// Europe/Berlin compare distinct), and daylight-saving gaps: a wall time
// that always falls in a gap in its timezone never occurs, yet its
// canonical form still describes the wall-clock predicate, so it
// compares distinct from a schedule whose date predicate never matches.
// It is for equality checks (idempotency hashes, change detection), not
// for display or storage.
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
//
// The timezone's UTC-offset segments are resolved once per matching
// date (see dayOffsetSegments) and every hour/minute combination that
// date is then evaluated arithmetically against them. Probing the zone
// per combination instead made a schedule whose matching hour falls in
// a daylight-saving gap every year (for example "* 2 1-7 10 */7" in
// Australia/Sydney, whose first Sunday of October springs forward
// 02:00 to 03:00) walk the full horizon at sixty probed wall times per
// matching date, each probe re-evaluating the zone rules for a
// far-future year.
func (s *Schedule) Next(after time.Time) time.Time {
	reference := after.In(s.location)
	year, month, day := reference.Date()
	weekday := int(reference.Weekday())
	// The walk is integer calendar arithmetic over wall dates, skipping
	// unselected months whole, so even a full-horizon search (a schedule
	// that never occurs) is a bounded loop over selected-month days. The
	// inclusive bound examines the reference date plus the same calendar
	// date one Gregorian cycle later.
	monthMask := s.fields[monthField].mask
	for offset := 0; offset <= nextHorizonDays; {
		if monthMask&(1<<uint(month)) == 0 {
			skip := daysInMonth(year, int(month)) - day + 1
			offset += skip
			weekday = (weekday + skip) % 7
			day = 1
			month++
			if month > time.December {
				month = time.January
				year++
			}
			continue
		}
		if s.matchesDay(day, weekday) {
			if instant, ok := s.nextOnDay(year, month, day, after); ok {
				return instant
			}
		}
		offset++
		weekday = (weekday + 1) % 7
		day++
		if day > daysInMonth(year, int(month)) {
			day = 1
			month++
			if month > time.December {
				month = time.January
				year++
			}
		}
	}
	return time.Time{}
}

// matchesDay reports whether a day-of-month/weekday pair in a selected
// month matches the day fields. When either day field carries the star
// bit both must match, with a stepped star field's value set still
// restricting ("*/2 * MON" is odd-date Mondays); when both are
// restricted either may match, per standard cron semantics.
func (s *Schedule) matchesDay(day, weekday int) bool {
	dayOfMonth := s.fields[dayOfMonthField]
	dayOfWeek := s.fields[dayOfWeekField]
	dayOfMonthMatches := dayOfMonth.mask&(1<<uint(day)) != 0
	dayOfWeekMatches := dayOfWeek.mask&(1<<uint(weekday)) != 0
	if dayOfMonth.star || dayOfWeek.star {
		return dayOfMonthMatches && dayOfWeekMatches
	}
	return dayOfMonthMatches || dayOfWeekMatches
}

// daysInMonth returns the number of days in the given month and year.
func daysInMonth(year, month int) int {
	if month == int(time.February) && !isLeapYear(year) {
		return 28
	}
	return maxDayOfMonth[month-1]
}

func isLeapYear(year int) bool {
	return year%4 == 0 && (year%100 != 0 || year%400 == 0)
}

// containsValue reports whether value is in the sorted values.
func containsValue(values []int, value int) bool {
	index := sort.SearchInts(values, value)
	return index < len(values) && values[index] == value
}

// nextOnDay returns the first occurrence on one matching wall-clock
// date strictly after after, in UTC. The date's offset segments are
// resolved once, so the hour/minute combinations cost only arithmetic
// however many of them fall in a gap or at or before after.
func (s *Schedule) nextOnDay(year int, month time.Month, day int, after time.Time) (time.Time, bool) {
	dayStart := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	segments := dayOffsetSegments(dayStart, s.location)
	for _, hour := range s.fields[hourField].values {
		for _, minute := range s.fields[minuteField].values {
			wall := dayStart.Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute)
			if instant, ok := firstInstant(wall, segments); ok && instant.After(after) {
				return instant.UTC(), true
			}
		}
	}
	return time.Time{}, false
}

// offsetSegment is a span of instants over which a location's UTC
// offset is constant: offset applies from start until the next
// segment's start. The first segment's start is the probe window's
// start and it is treated as extending before it; the last segment
// extends indefinitely.
type offsetSegment struct {
	start  time.Time
	offset int
}

// dayOffsetSegments resolves the UTC-offset segments covering every
// instant a wall time on the date starting at dayStart (a UTC
// container for the wall date) can map to. A wall time w at offset o
// is the instant w-o, and IANA offsets lie within a day of UTC
// (historically about -16h to +15h, including dateline moves), so
// those instants lie between 24h before and 48h after dayStart. The
// offset is probed every 12h across that window: a 12h probe
// interval can contain at most one offset transition in the IANA
// database, whose closest transitions are about four days apart
// (Africa/Freetown in 1939), and an interval whose endpoint offsets
// differ is binary-searched for the transition instant. A transition that only
// renames the zone, keeping the offset, does not affect wall times
// and needs no segment.
func dayOffsetSegments(dayStart time.Time, location *time.Location) []offsetSegment {
	probe := dayStart.Add(-24 * time.Hour)
	_, offset := probe.In(location).Zone()
	segments := make([]offsetSegment, 1, 2)
	segments[0] = offsetSegment{start: probe, offset: offset}
	for delta := -12 * time.Hour; delta <= 48*time.Hour; delta += 12 * time.Hour {
		next := dayStart.Add(delta)
		_, nextOffset := next.In(location).Zone()
		if nextOffset != offset {
			transition := offsetTransition(probe, next, offset, location)
			segments = append(segments, offsetSegment{start: transition, offset: nextOffset})
		}
		probe, offset = next, nextOffset
	}
	return segments
}

// offsetTransition returns the first instant in (lo, hi] whose UTC
// offset differs from loOffset, the offset at lo. Transition instants
// in the IANA database are whole seconds, so the search runs on whole
// seconds and lands exactly on the transition: a wall time at the
// first skipped minute maps to the transition instant itself under
// the old offset, and must not be classified as occurring.
func offsetTransition(lo, hi time.Time, loOffset int, location *time.Location) time.Time {
	loSecond, hiSecond := lo.Unix(), hi.Unix()
	for hiSecond-loSecond > 1 {
		midSecond := loSecond + (hiSecond-loSecond)/2
		if _, offset := time.Unix(midSecond, 0).In(location).Zone(); offset == loOffset {
			loSecond = midSecond
		} else {
			hiSecond = midSecond
		}
	}
	return time.Unix(hiSecond, 0).UTC()
}

// firstInstant converts a wall-clock time (carried in a UTC container)
// to the first instant at which the location's local fields equal it,
// given the offset segments covering the wall date. Under each
// segment's offset the wall time maps to one candidate instant, which
// occurs exactly when it lies inside that segment: a wall time in a
// spring-forward gap (or on a skipped day) yields no candidate, and
// an ambiguous fall-back wall time yields one per segment. Candidates
// lie in their segments, whose intervals are ordered, so the first
// occurring candidate is the earliest instant.
func firstInstant(wall time.Time, segments []offsetSegment) (time.Time, bool) {
	for i, segment := range segments {
		candidate := wall.Add(-time.Duration(segment.offset) * time.Second)
		if i > 0 && candidate.Before(segment.start) {
			continue
		}
		if i+1 < len(segments) && !candidate.Before(segments[i+1].start) {
			continue
		}
		return candidate, true
	}
	return time.Time{}, false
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
