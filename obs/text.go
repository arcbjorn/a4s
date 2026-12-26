package obs

import (
	"maps"
	"slices"
	"strconv"
	"strings"
)

// textBuilder renders Prometheus text exposition format.
//
// The format is simple enough to emit directly, and doing so keeps the metrics
// surface readable by a standard scraper without adding a client library to a
// project whose core packages are stdlib-only.
type textBuilder struct {
	out strings.Builder
}

func (b *textBuilder) metric(name, kind string, value float64) {
	b.out.WriteString("# TYPE ")
	b.out.WriteString(name)
	b.out.WriteString(" ")
	b.out.WriteString(kind)
	b.out.WriteString("\n")
	b.out.WriteString(name)
	b.out.WriteString(" ")
	b.out.WriteString(strconv.FormatFloat(value, 'g', -1, 64))
	b.out.WriteString("\n")
}

// family writes a gauge that has one value for each label value, in a stable order.
func (b *textBuilder) family(name, kind string, family family) {
	if len(family.values) == 0 {
		return
	}
	b.out.WriteString("# TYPE " + name + " " + kind + "\n")
	for _, value := range slices.Sorted(maps.Keys(family.values)) {
		b.out.WriteString(name + "{" + family.label + "=\"" + labelEscaper.Replace(value) + "\"} " +
			strconv.FormatInt(family.values[value], 10) + "\n")
	}
}

// series writes a gauge with several labels, in the order it was given.
func (b *textBuilder) series(name, kind string, series []Series) {
	if len(series) == 0 {
		return
	}
	b.out.WriteString("# TYPE " + name + " " + kind + "\n")
	for _, each := range series {
		labels := make([]string, len(each.Labels))
		for i, label := range each.Labels {
			labels[i] = label.Name + "=\"" + labelEscaper.Replace(label.Value) + "\""
		}
		b.out.WriteString(name + "{" + strings.Join(labels, ",") + "} " + strconv.FormatInt(each.Value, 10) + "\n")
	}
}

// labelEscaper escapes what would end a label value early.
var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func (b *textBuilder) String() string { return b.out.String() }
