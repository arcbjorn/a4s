package update

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// caddy is a host whose gateway is a real one, started from a configuration without sites
// as in the unit of install-beside.sh.
type caddy struct {
	Host
	program, config, home string
	process               *exec.Cmd
}

func (c *caddy) Systemctl(_ context.Context, _ string, _ ...string) error {
	if c.process != nil {
		if err := errors.Join(c.process.Process.Signal(os.Interrupt), c.process.Wait()); err != nil {
			return err
		}
	}
	c.process = exec.Command(c.program, "run", "--config", c.config)
	c.process.Env = []string{"HOME=" + c.home, "XDG_DATA_HOME=" + c.home, "XDG_CONFIG_HOME=" + c.home}
	return c.process.Start()
}

// Set A4S_CADDY to a Caddy to see how long sites are away while it is replaced.
func TestSitesAreBackAfterTheGatewayWasReplaced(t *testing.T) {
	program := os.Getenv("A4S_CADDY")
	if program == "" {
		t.Skip("A4S_CADDY is not set")
	}
	free := func() string {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		return listener.Addr().String()
	}
	admin, site, home := free(), free(), t.TempDir()
	c := &caddy{program: program, config: filepath.Join(home, "caddy.json"), home: home}
	if err := os.WriteFile(c.config, []byte(`{"admin":{"listen":"`+admin+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := c.Systemctl(ctx, "restart"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.process.Process.Kill() })
	sites := []byte(`{"admin":{"listen":"` + admin + `"},"apps":{"http":{"servers":{"one":{"listen":["` + site + `"],` +
		`"automatic_https":{"disable":true},"routes":[{"handle":[{"handler":"static_response","body":"here"}]}]}}}}}`)
	for i := 0; c.Post(ctx, "http://"+admin+"/load", sites) != nil; i++ {
		if i == 50 {
			t.Fatal("the gateway does not take its sites")
		}
		time.Sleep(100 * time.Millisecond)
	}

	asked, failed := 0, 0
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	done := make(chan struct{})
	var running sync.WaitGroup
	running.Go(func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(10 * time.Millisecond):
			}
			asked++
			response, err := client.Get("http://" + site)
			if err != nil {
				failed++
				continue
			}
			body, _ := io.ReadAll(response.Body)
			response.Body.Close()
			if string(body) != "here" {
				failed++
			}
		}
	})
	time.Sleep(300 * time.Millisecond)
	begin := time.Now()
	u := Updater{System: c, Units: DefaultUnits, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	config, err := c.Get(ctx, "http://"+admin+"/config/")
	if err != nil {
		t.Fatal(err)
	}
	if err := u.restartGateway(ctx, admin, config); err != nil {
		t.Fatal(err)
	}
	took := time.Since(begin)
	time.Sleep(300 * time.Millisecond)
	close(done)
	running.Wait()
	t.Logf("replaced in %v; %d of %d requests failed", took, failed, asked)
	if response, err := client.Get("http://" + site); err != nil {
		t.Fatal(err)
	} else {
		response.Body.Close()
	}
	if took > 3*time.Second {
		t.Errorf("it took %v", took)
	}
}
