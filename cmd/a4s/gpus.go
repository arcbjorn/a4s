package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/arcbjorn/a4s/control"
	a4snode "github.com/arcbjorn/a4s/node"
)

// gpus lists the graphics processors that this host could hand out. The installer asks for the
// same in the form that the inventory of a server has.
func (c *cli) gpus(args []string) error {
	flags := c.flagSet("gpus")
	only := flags.String("only", "auto", "GPU `names` separated by spaces, optionally with memory as NAME,MEGABYTES; auto for all, none for none")
	jsonOutput := flags.Bool("json", false, "print JSON in the format of the inventory")
	directories := flags.String("cdi", strings.Join(a4snode.GPUDirectories, ","), "CDI `directories`, separated by commas")
	if err := parse(flags, args, "only"); err != nil {
		return err
	}
	found, damaged := a4snode.FindGPUs(strings.Split(*directories, ",")...)
	if damaged != nil {
		fmt.Fprintf(c.stderr, "a4s: %v\n", damaged)
	}
	a4snode.MeasureGPUs(found)
	chosen, err := chooseGPUs(found, *only)
	if err != nil {
		return err
	}
	if *jsonOutput {
		inventory := make([]control.GPU, 0, len(chosen))
		for _, each := range chosen {
			inventory = append(inventory, each.GPU)
		}
		return json.NewEncoder(c.stdout).Encode(inventory)
	}
	if len(chosen) == 0 {
		fmt.Fprintln(c.stdout, `No GPUs found. Install the container toolkit of the GPU vendor, which creates CDI files in /etc/cdi or /var/run/cdi:
  NVIDIA: NVIDIA Container Toolkit. Before version 1.18, also run: nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml
  AMD:    AMD Container Toolkit, then run: amd-ctk cdi generate
Then run the a4s installer again.`)
		return nil
	}
	table := tabwriter.NewWriter(c.stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(table, "GPU\tMEMORY\tALIASES\tCDI FILE")
	for _, each := range chosen {
		memory := "unknown"
		if each.MemoryMB > 0 {
			memory = fmt.Sprintf("%d MB", each.MemoryMB)
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", each.Device, memory, cmp.Or(strings.Join(each.Also, " "), "-"), each.File)
	}
	return table.Flush()
}

// chooseGPUs takes what somebody named out of what is there. Any name of a GPU will do, and it
// goes by the one that was given.
func chooseGPUs(found []a4snode.FoundGPU, only string) ([]a4snode.FoundGPU, error) {
	switch only {
	case "auto":
		return found, nil
	case "none", "":
		return nil, nil
	}
	var chosen []a4snode.FoundGPU
	taken := make(map[int]string)
	for _, word := range strings.Fields(only) {
		name, memory, measured := strings.Cut(word, ",")
		if err := control.ValidateGPUDevice(name); err != nil {
			return nil, err
		}
		at := slices.IndexFunc(found, func(gpu a4snode.FoundGPU) bool { return gpu.Device == name || slices.Contains(gpu.Also, name) })
		if at < 0 {
			return nil, fmt.Errorf("nothing on this host describes GPU %s; a4s gpus lists what is there", name)
		}
		if before := taken[at]; before != "" {
			return nil, fmt.Errorf("%s and %s are the same GPU", before, name)
		}
		taken[at] = name
		gpu := found[at]
		gpu.Device = name
		if measured {
			megabytes, err := strconv.Atoi(memory)
			if err != nil || megabytes < 1 {
				return nil, fmt.Errorf("%q does not say how many megabytes %s has", memory, name)
			}
			gpu.MemoryMB = megabytes
		}
		chosen = append(chosen, gpu)
	}
	return chosen, nil
}

// openGPUs is what a node hands out. One whose driver is not there yet is no reason not to
// start: everything else runs without it.
func openGPUs(logger *slog.Logger, names string) (*a4snode.GPUs, error) {
	if names == "" {
		return nil, nil
	}
	gpus := &a4snode.GPUs{Allowed: strings.Split(names, ",")}
	for _, name := range gpus.Allowed {
		if err := control.ValidateGPUDevice(name); err != nil {
			return nil, errors.Join(errors.New("gpus are names with commas between them"), err)
		}
		if _, err := gpus.Spec([]string{name}); err != nil {
			logger.Warn("this GPU cannot be handed out now", slog.String("gpu", name), slog.Any("error", err))
			continue
		}
		logger.Info("hands out a GPU", slog.String("gpu", name))
	}
	return gpus, nil
}
