package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/arcbjorn/a4s/control"
	a4snode "github.com/arcbjorn/a4s/node"
	"github.com/arcbjorn/a4s/obs"
)

// modelsBesideNames puts the model gateway where the DNS server of the node is, which is an
// address that every container can reach. A node that was installed before there was one gets
// it with the next version.
const modelsBesideNames = "auto"

// modelsAddress is where the model gateway listens, and invalid if there is none.
func modelsAddress(configured, names string) (netip.AddrPort, error) {
	switch configured {
	case "":
		return netip.AddrPort{}, nil
	case modelsBesideNames:
		address, err := netip.ParseAddr(names)
		if err != nil {
			return netip.AddrPort{}, nil
		}
		return netip.AddrPortFrom(address, a4snode.ModelGatewayPort), nil
	}
	address, err := netip.ParseAddrPort(configured)
	if err != nil || !address.Addr().Is4() || address.Addr().IsUnspecified() || address.Addr().IsLoopback() {
		return netip.AddrPort{}, fmt.Errorf("models: %q is not an IPv4 address of this node with a port, which containers can reach", configured)
	}
	return address, nil
}

// modelsURL is what containers are told. The name says what it is, and stays when the subnet of
// the containers changes.
func modelsURL(at netip.AddrPort, named bool) string {
	switch {
	case !at.IsValid():
		return ""
	case named:
		return "http://" + a4snode.ModelGatewayName + ":" + strconv.Itoa(int(at.Port()))
	}
	return "http://" + at.String()
}

// serveModels keeps the model gateway listening, and its counts on disk. They are written when a
// request ends, so that a4s usage has it at once, and no more than once a second. That second is
// what a crash can lose.
func serveModels(ctx context.Context, logger *slog.Logger, gateway *a4snode.ModelGateway, meter *a4snode.ModelMeter, address string) {
	go func() {
		reported := ""
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case <-meter.News():
			}
			err := meter.Save()
			if err != nil && err.Error() != reported {
				logger.Error("the use of models is not written down", slog.Any("error", err))
				reported = err.Error()
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			if err != nil {
				// It is tried again, also if nothing else is used.
				meter.Again()
			}
		}
	}()
	logger.Info("serving models", slog.String("addr", address))
	reported := ""
	for {
		err := gateway.ListenAndServe(address)
		if err == nil || ctx.Err() != nil {
			return
		}
		if err.Error() != reported {
			logger.Warn("the model gateway is not available to containers, will keep trying", slog.Any("error", err))
			reported = err.Error()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// recordModels keeps the numbers about the use of models up to date. They are those of the
// day, so they begin at zero at midnight in UTC, which a scraper takes for a counter that was
// started again.
func recordModels(ctx context.Context, metrics *obs.Metrics, meter *a4snode.ModelMeter, desired *a4snode.DesiredState) {
	ticker := time.NewTicker(usageInterval)
	defer ticker.Stop()
	for {
		tokens, requests, cost := modelSeries(meter.Usage())
		metrics.SetSeries("a4s_model_tokens_today", tokens)
		metrics.SetSeries("a4s_model_requests_today", requests)
		metrics.SetSeries("a4s_model_cost_millis_today", cost)
		tokenLimits, costLimits := make(map[string]int64), make(map[string]int64)
		for _, entry := range desired.List() {
			if entry.Group == nil || entry.Group.Models == nil || entry.Group.Models.Budget == nil {
				continue
			}
			if limit := entry.Group.Models.Budget.TokensPerDay; limit > 0 {
				tokenLimits[entry.Workload] = limit
			}
			if limit := entry.Group.Models.Budget.CostMillisPerDay; limit > 0 {
				costLimits[entry.Workload] = limit
			}
		}
		metrics.SetGauges("a4s_model_tokens_limit", "workload", tokenLimits)
		metrics.SetGauges("a4s_model_cost_millis_limit", "workload", costLimits)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func modelSeries(used map[string]a4snode.ModelDay) (tokens, requests, cost []obs.Series) {
	for _, workload := range slices.Sorted(maps.Keys(used)) {
		for _, model := range slices.Sorted(maps.Keys(used[workload].Models)) {
			count := used[workload].Models[model]
			labels := []obs.Label{{Name: "workload", Value: workload}, {Name: "model", Value: model}}
			for _, kind := range []struct {
				name  string
				value int64
			}{{"input", count.Input}, {"cached_input", count.CachedInput}, {"cache_write", count.CacheWrite}, {"output", count.Output}} {
				tokens = append(tokens, obs.Series{Labels: append(slices.Clone(labels), obs.Label{Name: "kind", Value: kind.name}), Value: kind.value})
			}
			requests = append(requests, obs.Series{Labels: labels, Value: count.Requests})
			if count.CostNanos > 0 {
				cost = append(cost, obs.Series{Labels: labels, Value: count.CostNanos / control.NanosPerMilli})
			}
		}
	}
	return tokens, requests, cost
}

// usage shows what the workloads on this host used of language models. Like logs, it reads what
// the node agent keeps, and says nothing about other hosts.
func (c *cli) usage(args []string) error {
	flags := c.flagSet("usage")
	days := flags.Int("days", 1, "number of days to show, 1 to 31; days are in UTC")
	asJSON := flags.Bool("json", false, "print JSON")
	path := flags.String("file", "/var/lib/a4s/model-usage.json", "usage file of the node agent")
	if err := parse(flags, args, "days"); err != nil {
		return err
	}
	if *days < 1 || *days > 31 {
		return errors.New("days is between 1 and 31")
	}
	file, err := a4snode.ReadModelUsage(*path)
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("%w; the file belongs to root, so try it with sudo", err)
	}
	if err != nil {
		return err
	}
	since := time.Now().UTC().AddDate(0, 0, 1-*days).Format(time.DateOnly)
	shown := make([]a4snode.ModelUsageDay, 0, *days)
	for _, day := range append([]a4snode.ModelUsageDay{{Day: file.Day, Workloads: file.Workloads}}, file.Before...) {
		if day.Day >= since && len(day.Workloads) > 0 {
			shown = append(shown, day)
		}
	}
	if *asJSON {
		return json.NewEncoder(c.stdout).Encode(shown)
	}
	if len(shown) == 0 {
		fmt.Fprintln(c.stdout, "No workload on this host has used a model.")
		return nil
	}
	table := tabwriter.NewWriter(c.stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(table, "DAY\tWORKLOAD\tMODEL\tREQUESTS\tINPUT\tCACHED\tOUTPUT\tCOST")
	for _, day := range shown {
		for _, workload := range slices.Sorted(maps.Keys(day.Workloads)) {
			models := day.Workloads[workload].Models
			for _, model := range slices.Sorted(maps.Keys(models)) {
				count, cost := models[model], "-"
				if count.CostNanos > 0 {
					cost = strconv.FormatFloat(float64(count.CostNanos)/1e9, 'f', 4, 64)
				}
				fmt.Fprintf(table, "%s\t%s\t%s\t%d\t%d\t%d\t%d\t%s\n", day.Day, workload, model, count.Requests,
					count.Input+count.CachedInput+count.CacheWrite, count.CachedInput, count.Output, cost)
			}
		}
	}
	return table.Flush()
}
