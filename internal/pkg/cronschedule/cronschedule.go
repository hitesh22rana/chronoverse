// Package cronschedule parses workflow cron schedules and computes their
// next occurrence.
//
// A schedule is a standard five-field cron expression (minute, hour,
// day-of-month, month, day-of-week) or one of the descriptors @yearly,
// @annually, @monthly, @weekly, @daily, @midnight and @hourly, evaluated in
// an IANA timezone. Lists, ranges, steps and month/weekday names are
// supported, as is day-of-week 7 for Sunday. The usual cron
// day-of-month/day-of-week semantics apply: a day field starting with "*"
// (including a stepped form such as "*/2") carries the star bit, and when
// either day field carries it both fields must match (the stepped set
// still restricts); only when both day fields are restricted (neither
// starts with "*") does either field matching suffice. Seconds fields,
// @every, TZ=/CRON_TZ= prefixes, "?" placeholders and signed numbers are
// rejected: the timezone is a separate, explicit input. Expressions that
// can never occur (for example February 30) are rejected by Parse.
//
// Next returns the first occurrence strictly after a reference time. Wall
// clock times that fall in a daylight-saving gap do not occur that day.
// Ambiguous wall clock times during fall-back depend on the minute and
// hour fields: when either carries the star bit (the field starts with
// "*", including stepped forms such as "*/5") the schedule fires at both
// instants of the repeated wall time, so an every-minute or hourly
// schedule keeps its cadence through the fold; when both fields are
// fixed (neither starts with "*") it fires once, at the first (earlier)
// instant, regardless of where the reference time sits. Missed
// occurrences are the caller's concern: scheduling sites anchor the
// reference time so missed runs coalesce instead of bursting.
package cronschedule

import (
	"errors"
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

// ErrNoOccurrence reports that a schedule has no occurrence within the
// search horizon: the date predicate never matches (February 30), or
// every matching wall time falls in a daylight-saving gap in its
// timezone. Parse and NextAfter wrap it, so callers can distinguish a
// schedule that can never fire from a malformed expression or timezone
// with errors.Is.
var ErrNoOccurrence = errors.New("no occurrence")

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
	name string
	min  int
	// max is the largest canonical value: "*" and a single value with
	// a step expand up to it.
	max int
	// inputMax is the largest explicit token accepted. It exceeds max
	// only for day-of-week, where 7 is an alias spelling of Sunday
	// (0): ranges treat it positionally, as the day after Saturday,
	// so "5-7" is Friday through Sunday and "7-7" is Sunday alone,
	// while expansion canonicalizes it to 0.
	inputMax int
	names    map[string]int
	// aliases maps an accepted input value to its canonical value
	// (day-of-week 7 to Sunday 0).
	aliases map[int]int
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
	{name: "minute", min: 0, max: 59, inputMax: 59},
	{name: "hour", min: 0, max: 23, inputMax: 23},
	{name: "day-of-month", min: 1, max: 31, inputMax: 31},
	{name: "month", min: 1, max: 12, inputMax: 12, names: monthNames},
	{
		name: "day-of-week", min: 0, max: 6, inputMax: 7,
		names: weekdayNames, aliases: map[int]int{7: 0},
	},
}

// parsedField is one cron field expanded to its canonical value set
// (day-of-week 7 is stored as Sunday 0). star reports whether the field
// carries the cron star bit: following Vixie cron, a field whose first
// character is "*" carries it, including stepped forms such as "*/2"
// (whose value set still restricts matching) and lists starting with a
// star item such as "*/2,15"; a star item later in a list ("15,*/2")
// does not. The bit decides the day-of-month/day-of-week AND/OR rule,
// and for the minute and hour fields it also decides fall-back
// behavior: a schedule whose minute or hour field carries it fires at
// both instants of an ambiguous wall time (see Schedule.Next).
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
// an empty timezone becomes UTC. The timezone must be a valid IANA name
// and is canonicalized through the IANA alias links (for example Etc/UTC,
// US/Eastern and Africa/Accra become UTC, America/New_York and
// Africa/Abidjan); letter case is ignored for names in the timezone
// manifest, so "america/new_york" and "etc/utc" resolve to
// America/New_York and UTC. Host-dependent names such as "Local" are
// rejected in any letter case. An expression with no occurrence within
// the search horizon (for example February 30) is rejected with an error
// wrapping ErrNoOccurrence.
func Parse(expression, timezone string) (*Schedule, error) {
	return parse(expression, timezone, true)
}

// ParseWithoutOccurrenceCheck is Parse without the future-occurrence
// check: syntax, length bounds and timezone canonicalization are still
// validated, but a schedule that can never occur (for example February
// 30, or a wall time a timezone-rule change moved into a permanent
// daylight-saving gap) parses successfully. It exists for callers that
// must identify a command before deciding whether it is new — an
// idempotent replay of a command accepted when the schedule still
// occurred must return its recorded result, so the occurrence check
// belongs after the replay decision, on new commands only (see Parse).
func ParseWithoutOccurrenceCheck(expression, timezone string) (*Schedule, error) {
	return parse(expression, timezone, false)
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
		canonical:  canonicalExpression(parsed, zone),
		timezone:   zone,
		location:   location,
		fields:     parsed,
	}
	if checkOccurrence && schedule.Next(time.Now()).IsZero() {
		return nil, fmt.Errorf("cron expression %q has %w in timezone %s; check the scheduled time as well as the day-of-month and month fields", normalized, ErrNoOccurrence, zone)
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
			// The step runs over canonical values up to spec.max, so
			// day-of-week "7/2" starts at Sunday and means the same
			// as "SUN/2" and "0/2", and existing forms keep their
			// meaning: "1/2" is Monday/Wednesday/Friday and "5/2"
			// is Friday alone, with no Sunday appearing from the
			// alias value 7. A stepped range, by contrast, steps
			// positionally through its endpoints: "5-7/2" is
			// Friday and Sunday, "1-7/2" adds Sunday to "1/2".
			high = value
			if hasStep {
				low = canonicalFieldValue(value, spec)
				high = spec.max
			}
		}
		for value := low; value <= high; value += step {
			seen[canonicalFieldValue(value, spec)] = true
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

// canonicalFieldValue maps an accepted input value to the value stored
// in the field's set: day-of-week 7 becomes Sunday 0, every other value
// is itself.
func canonicalFieldValue(value int, spec fieldSpec) int {
	if canonical, ok := spec.aliases[value]; ok {
		return canonical
	}
	return value
}

// parseFieldValue parses a single unsigned number or field name within
// the field's input bounds (day-of-week accepts 7 as well as 0-6 and
// SUN-SAT; the alias is canonicalized during expansion, not here, so
// range endpoints keep their positional order). Signed numbers, "?"
// and names in numeric fields are rejected.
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
	if err != nil || value < spec.min || value > spec.inputMax {
		return 0, fmt.Errorf("%s value %q out of range (%d-%d)", spec.name, token, spec.min, spec.inputMax)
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

// canonicalExpression renders the schedule's wall-clock predicate and
// fall-back fold mode in a normalized form: minute, hour and month as
// sorted value sets (so respellings such as @daily vs "0 0 * * *", MON
// vs 1, SUN vs 7, leading zeros and reordered lists compare equal), a
// trailing fold-mode token, and the day-of-month/day-of-week predicate
// reduced to a representative that depends only on which calendar dates
// match. The fold mode is part of the schedule's firing instants, not
// just its spelling: "0 * * * *" fires at both instants of an ambiguous
// wall time while "0 0-23 * * *" fires only at the first, and
// "*/1 0 * * *" likewise differs from "0-59 0 * * *", so the token
// separates them. Only the combined mode matters — whether the minute
// field, the hour field or both carry the star bit — because that
// alone decides both-folds versus first-fold firing; which field
// carries it does not change the instants when the value sets agree.
// UTC is the exception: it never folds, so the token is normalized
// there and "* * * * *" and "0-59 0-23 * * *" compare equal in UTC
// (including through aliases that canonicalize to UTC) while staying
// distinct in every other timezone.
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
//     fields and fold mode say: it has no firing instants either way.
//
// Covering is judged against the selected months, so "1-29 2 *" is every
// day in February while "1-29 2,3 *" is not every day in March, and
// "1-28 2 *" misses leap day. With the timezone held fixed, two
// schedules share a canonical form exactly when their wall-clock
// predicates match the same dates and times and their fold modes agree
// (in UTC the fold mode is normalized away, so agreement is automatic);
// see Schedule.Canonical for the limits of that statement. The timezone
// is the canonical zone name, so aliases of UTC normalize too.
func canonicalExpression(fields []parsedField, timezone string) string {
	months := fields[monthField].values
	dayOfMonth := fields[dayOfMonthField]
	dayOfWeek := fields[dayOfWeekField]
	existing := existingDayOfMonth(dayOfMonth.values, months)

	if !dayOfMonth.star && !dayOfWeek.star {
		// OR mode: either day field matching suffices.
		if len(existing) > 0 {
			if coversMonths(existing, months) || len(dayOfWeek.values) == len(fullDayOfWeek) {
				return renderCanonical(fields, timezone, fullDayOfMonth, true, months, fullDayOfWeek, true)
			}
			return renderCanonical(fields, timezone, existing, false, months, dayOfWeek.values, false)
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
			return renderCanonical(fields, timezone, fullDayOfMonth, true, keptMonths, fullDayOfWeek, true)
		}
		existing = fullDayOfMonth
	}
	return renderCanonical(fields, timezone, existing, false, keptMonths, dayOfWeek.values, true)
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
// day predicate (day-of-month and day-of-week sets annotated with the
// representative star flags) and the fold mode decided by the minute
// and hour star bits in the canonical timezone.
func renderCanonical(fields []parsedField, timezone string, days []int, daysStar bool, months, weekdays []int, weekdaysStar bool) string {
	return strings.Join([]string{
		joinValues(fields[minuteField].values),
		joinValues(fields[hourField].values),
		joinValues(days) + starSuffix(daysStar),
		joinValues(months),
		joinValues(weekdays) + starSuffix(weekdaysStar),
		foldMode(fields, timezone),
	}, " ")
}

// foldMode names the schedule's fall-back behavior: both instants of an
// ambiguous wall time when the minute or hour field carries the star
// bit, the first instant only when both are fixed. In UTC there is no
// fold to behave in, so both spellings normalize to the same token and
// compare equal; every other timezone keeps the distinction, even one
// that currently observes no daylight saving.
func foldMode(fields []parsedField, timezone string) string {
	if timezone == DefaultTimezone {
		return "no-fold"
	}
	if fields[minuteField].star || fields[hourField].star {
		return "both-folds"
	}
	return "first-fold"
}

// bothFolds reports whether the schedule fires at both instants of an
// ambiguous wall time; see foldMode.
func (s *Schedule) bothFolds() bool {
	return s.fields[minuteField].star || s.fields[hourField].star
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

// timezoneByLowercase folds every manifest name — canonical names and
// aliases alike — through its lowercase form to the canonical name that
// gets stored, so letter case never splits a schedule: "utc",
// "america/new_york", "etc/utc" and "us/eastern" resolve to UTC,
// America/New_York, UTC and America/New_York. The tables are generated
// from the deployment image's tzdata build profile (see
// scripts/timezone), under which merged names are links to their
// canonical zone.
var timezoneByLowercase = mustBuildTimezoneIndex(timezoneCanonicalNames, timezoneAliases)

// mustBuildTimezoneIndex builds the lowercase timezone index. Two names
// folding to the same lowercase form must denote the same canonical
// zone; a collision denoting two zones would make case-insensitive
// resolution ambiguous, so it is a generated-data error and panics at
// startup rather than silently picking one (the manifest generator
// rejects such collisions too).
func mustBuildTimezoneIndex(canonicalNames []string, aliases map[string]string) map[string]string {
	index := make(map[string]string, len(canonicalNames)+len(aliases))
	record := func(name, canonical string) {
		lower := strings.ToLower(name)
		if previous, ok := index[lower]; ok && previous != canonical {
			panic(fmt.Sprintf("cronschedule: timezone name %q denotes both %q and %q", lower, previous, canonical))
		}
		index[lower] = canonical
	}
	for _, name := range canonicalNames {
		record(name, name)
	}
	for alias, canonical := range aliases {
		record(alias, canonical)
	}
	return index
}

// canonicalTimezone validates a timezone name and resolves it, ignoring
// letter case for manifest names, through the IANA alias links to the
// canonical zone name that gets stored, so equivalent inputs (empty,
// UTC, utc, Etc/UTC; Africa/Accra, africa/accra, Africa/Abidjan) store
// and compare identically. A name the manifest does not know is stored
// as itself if the image tzdata can load it under that exact spelling,
// so a zone added by a newer tzdata than the manifest still works;
// an unknown name in any other spelling is rejected.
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

	// The index resolves canonical names to themselves and aliases
	// directly to their canonical zone (the generated tables contain
	// no alias chains; the manifest alignment test pins every alias
	// to its claimed canonical name).
	canonical := zone
	if resolved, ok := timezoneByLowercase[strings.ToLower(zone)]; ok {
		canonical = resolved
	}
	// No second length check: canonical is the bounded input, UTC, or a
	// manifest name from the generated tables (all well under the bound).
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
// predicate and fall-back fold mode compare equal: descriptors expanded,
// names and leading zeros resolved to sorted value sets, the day
// predicate reduced to the calendar dates it matches (see
// canonicalExpression), the fold mode recorded (a star minute or hour
// field fires at both instants of an ambiguous wall time, fixed fields
// only at the first, so "0 * * * *" and "0 0-23 * * *" compare
// distinct outside UTC), and the timezone canonicalized. UTC never
// folds, so the fold mode is normalized away there and those two
// compare equal in UTC, as do "* * * * *" and "0-59 0-23 * * *". For a
// fixed canonical timezone, equal canonical forms denote the same
// firing instants. The limits are the timezone itself, which compares
// by canonical IANA name rather than by offset rules (Europe/Paris and
// Europe/Berlin compare distinct), daylight-saving gaps (a wall time
// that always falls in a gap in its timezone never occurs, yet its
// canonical form still describes the wall-clock predicate, so it
// compares distinct from a schedule whose date predicate never
// matches), and the fold mode itself outside UTC, which is recorded
// whether or not the timezone ever folds a selected wall time: for an
// hour the fold never reaches, or in a zone with no daylight saving,
// both-folds and first-fold forms fire at the same instants yet compare
// distinct. It is for equality checks (idempotency hashes, change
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
// horizon (NextAfter reports that case as an error wrapping
// ErrNoOccurrence).
//
// The search walks wall-clock dates in the schedule's timezone, starting
// at the reference time's local date — one date earlier for a
// both-folds schedule, whose second-fold occurrence can belong to the
// previous wall date when the ambiguous interval crosses midnight
// (America/Goose_Bay fell back 00:01 to 23:01 in 2010, so an
// every-minute schedule anchored at 00:00 first-fold next fires at
// 23:01 second-fold on the previous date) — and within each matching
// date the sorted hour/minute combinations. Wall times in a
// daylight-saving gap have no instant and are skipped that day.
// Ambiguous wall times during fall-back fire at both instants when the
// minute or hour field carries the star bit, keeping an every-minute
// or hourly cadence through the repeated hour, and at their earlier
// instant only when both fields are fixed, so a fixed-time schedule
// runs once even when the reference time sits inside the repeated hour.
// The earliest firing instant strictly after after wins; candidate
// instants are compared as instants, not in wall order, because the
// second fold of an early wall time precedes the first fold of a later
// one — across wall dates too: at Goose Bay the next date's 00:00
// first-fold (03:00Z) precedes the previous date's 23:01 second-fold
// (03:01Z), so returning the first date with a candidate would skip
// it. The search therefore keeps the earliest candidate seen and
// continues until a wall date whose earliest possible instant cannot
// beat it: IANA offsets lie within a day of UTC, so no candidate on a
// date starting (as UTC) at least a day after the best candidate can
// precede it. Walking wall dates instead of instants keeps sub-hour and
// multi-hour shifts (Lord Howe, Chatham, Troll), midnight transitions
// (Beirut, Cairo) and full-day skips (Pacific/Apia in 2011) correct,
// where instant-stepping searches return past, non-matching or
// wrong-fold occurrences or never terminate.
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
	offset := 0
	if s.bothFolds() {
		// A second-fold occurrence on the previous wall date can
		// still lie ahead when the ambiguous interval crosses
		// midnight; examine that date too. The offset starts at -1
		// so the horizon still ends one Gregorian cycle after the
		// reference date.
		previous := time.Date(year, month, day-1, 0, 0, 0, 0, time.UTC)
		year, month, day = previous.Date()
		weekday = (weekday + 6) % 7
		offset = -1
	}
	// The walk is integer calendar arithmetic over wall dates, skipping
	// unselected months whole, so even a full-horizon search (a schedule
	// that never occurs) is a bounded loop over selected-month days. The
	// inclusive bound examines the reference date plus the same calendar
	// date one Gregorian cycle later.
	monthMask := s.fields[monthField].mask
	var best time.Time
	found := false
	for offset <= nextHorizonDays {
		if found && !time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Add(-24*time.Hour).Before(best) {
			// Every candidate on this and later wall dates is at
			// or after best (see the bound above), so best is the
			// earliest occurrence. Adjacent dates that overlap
			// best in instant order have already been compared.
			return best
		}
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
			if instant, ok := s.nextOnDay(year, month, day, after); ok && (!found || instant.Before(best)) {
				best, found = instant, true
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
	// The horizon ended: best is the earliest candidate within it, or
	// the zero time when none was found.
	return best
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

// nextOnDay returns the earliest occurrence on one matching wall-clock
// date strictly after after, in UTC. The date's offset segments are
// resolved once, so the hour/minute combinations cost only arithmetic
// however many of them fall in a gap or at or before after.
//
// Under each segment's offset a wall time maps to one candidate
// instant, which occurs exactly when it lies inside that segment: a
// wall time in a spring-forward gap (or on a skipped day) yields no
// candidate, and an ambiguous fall-back wall time yields one per
// segment. A both-folds schedule (star minute or hour field) fires at
// every occurring candidate; a fixed-time schedule fires only at the
// first, so its later candidates are not considered even when the
// reference time sits between the folds. On a date with an offset
// transition every combination is examined and the earliest candidate
// strictly after after wins, because wall order is not instant order
// across a fold: the second fold of 01:00 precedes the first fold of
// 01:59, so returning the first candidate past after in wall order
// would skip occurrences. On a single-segment date candidates ascend
// with wall time, so the first candidate past after is the earliest,
// and a date lying wholly at or before after (the previous date a
// both-folds search examines) needs no scan at all.
func (s *Schedule) nextOnDay(year int, month time.Month, day int, after time.Time) (time.Time, bool) {
	dayStart := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	segments := dayOffsetSegments(dayStart, s.location)
	if len(segments) == 1 &&
		!dayStart.Add(24*time.Hour-time.Duration(segments[0].offset)*time.Second).After(after) {
		return time.Time{}, false
	}
	bothFolds := s.bothFolds()
	var best time.Time
	found := false
	for _, hour := range s.fields[hourField].values {
		for _, minute := range s.fields[minuteField].values {
			wall := dayStart.Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute)
			for i, segment := range segments {
				candidate := wall.Add(-time.Duration(segment.offset) * time.Second)
				if i > 0 && candidate.Before(segment.start) {
					continue
				}
				if i+1 < len(segments) && !candidate.Before(segments[i+1].start) {
					continue
				}
				if candidate.After(after) && (!found || candidate.Before(best)) {
					best, found = candidate, true
					if len(segments) == 1 {
						return best.UTC(), true
					}
				}
				if !bothFolds {
					break
				}
			}
		}
	}
	return best.UTC(), found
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
// interval can contain at most one offset transition in a canonical
// zone of the deployment tzdata profile, whose closest transitions
// are about a week apart (America/Cambridge_Bay in 2000), and an
// interval whose endpoint offsets differ is binary-searched for the
// transition instant. A transition that only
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

// NextAfter parses the schedule and returns the first occurrence strictly
// after after, in UTC. It errors when the schedule has no occurrence
// within the search horizon, wrapping ErrNoOccurrence so callers can
// distinguish that case from a malformed schedule and never format a
// zero time as a scheduled instant.
func NextAfter(expression, timezone string, after time.Time) (time.Time, error) {
	schedule, err := parse(expression, timezone, false)
	if err != nil {
		return time.Time{}, err
	}
	next := schedule.Next(after)
	if next.IsZero() {
		return time.Time{}, fmt.Errorf("cron expression %q has %w after %s", schedule.expression, ErrNoOccurrence, after.Format(time.RFC3339))
	}
	return next, nil
}
