package kube

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/arcbjorn/a4s/control"
)

// Kubernetes reads a schedule with github.com/robfig/cron, which allows names, macros and "?",
// and reads a step without a range as one up to the end. a4s takes numbers only, and there
// "5/15" is minute 5 and nothing else. So a schedule is written out.

var cronMacros = map[string]string{
	"@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *", "@monthly": "0 0 1 * *",
	"@weekly": "0 0 * * 0", "@daily": "0 0 * * *", "@midnight": "0 0 * * *", "@hourly": "0 * * * *",
}

var (
	cronMonths = map[string]string{
		"jan": "1", "feb": "2", "mar": "3", "apr": "4", "may": "5", "jun": "6",
		"jul": "7", "aug": "8", "sep": "9", "oct": "10", "nov": "11", "dec": "12",
	}
	cronDays = map[string]string{"sun": "0", "mon": "1", "tue": "2", "wed": "3", "thu": "4", "fri": "5", "sat": "6"}
)

// plainCron returns a schedule in the form that a4s takes.
func plainCron(schedule string) (string, error) {
	if strings.HasPrefix(schedule, "@") {
		plain, known := cronMacros[strings.ToLower(schedule)]
		if !known {
			return "", fmt.Errorf("%q is no time that a clock shows", schedule)
		}
		return plain, nil
	}
	if strings.Contains(schedule, "TZ=") {
		return "", fmt.Errorf("a4s goes by UTC; write the time in it")
	}
	fields := strings.Fields(schedule)
	if len(fields) != 5 {
		return "", fmt.Errorf("a schedule has five fields, and %q has %d", schedule, len(fields))
	}
	highest := []int{59, 23, 31, 12, 6}
	names := []map[string]string{nil, nil, nil, cronMonths, cronDays}
	for i, field := range fields {
		parts := strings.Split(field, ",")
		for j, part := range parts {
			part, step, stepped := strings.Cut(part, "/")
			low, high, ranged := strings.Cut(part, "-")
			if number, named := names[i][strings.ToLower(low)]; named {
				low = number
			}
			if number, named := names[i][strings.ToLower(high)]; named {
				high = number
			}
			switch {
			case part == "?" || part == "*":
				part = "*"
			case ranged:
				part = low + "-" + high
			case stepped:
				part = low + "-" + strconv.Itoa(highest[i])
			default:
				part = low
			}
			if stepped {
				part += "/" + step
			}
			parts[j] = part
		}
		fields[i] = strings.Join(parts, ",")
	}
	plain := strings.Join(fields, " ")
	if _, err := control.ParseCron(plain); err != nil {
		return "", err
	}
	return plain, nil
}
