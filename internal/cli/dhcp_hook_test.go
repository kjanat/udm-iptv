package cli

import (
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/config/configtest"
	"github.com/kjanat/udm-iptv/internal/network"
	"github.com/kjanat/udm-iptv/internal/service"
)

func TestRecoverableDHCPHooksDoNotReportExceptions(t *testing.T) {
	for _, action := range []string{"leasefail", "nak"} {
		t.Run(action, func(t *testing.T) {
			capture := captureTelemetry(t)
			directory := t.TempDir()
			path := filepath.Join(directory, "config.json")
			value := configtest.Custom()
			value.Telemetry = value.Telemetry.WithRecordedReportingAnswer(true)
			value.Telemetry.Errors, value.Telemetry.Logs = true, true
			if err := config.Save(path, value); err != nil {
				t.Fatal(err)
			}
			var output strings.Builder
			application := &Application{ConfigPath: path, StateDir: directory, Out: io.Discard, Err: &output}
			command := application.root()
			command.SetArgs([]string{"dhcp-hook", action})
			if err := command.Execute(); err != nil {
				t.Fatalf("recoverable hook failed: %v", err)
			}
			if !strings.Contains(output.String(), "client will retry") {
				t.Fatal("missing local retry warning")
			}
			reported := capture.output()
			if strings.Contains(reported, `"exception"`) || !strings.Contains(reported, "client will retry") {
				t.Fatalf("expected warning without exception: %s", reported)
			}
		})
	}
}

func TestDHCPHookNamesTheCallbackItFailedToHandle(t *testing.T) {
	t.Setenv(service.OwnerEnvironment, "")
	t.Setenv("interface", "")
	directory := t.TempDir()
	application := &Application{ConfigPath: filepath.Join(directory, "config.json"), StateDir: directory, Out: io.Discard, Err: io.Discard}
	command := application.root()
	command.SetArgs([]string{"dhcp-hook", "bound"})
	err := command.Execute()
	if err == nil || !strings.Contains(err.Error(), "handle the DHCP bound callback: read the DHCP lease from the environment") {
		t.Fatalf("hook without a lease interface: %v", err)
	}
}

func TestLeaseRoutingFromConfigurationCarriesNATDestinations(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.json")
	value := configtest.Custom()
	value.WAN.DHCPRoutes = config.RoutesNATDestinations
	value.WAN.NATDestinations = []string{"10.0.0.0/8", "85.206.131.0/24"}
	if err := config.Save(path, value); err != nil {
		t.Fatal(err)
	}
	routing := leaseRoutingFromConfiguration(path, config.RoutesNoDefault)
	if routing.Policy != config.RoutesNATDestinations || !slices.Equal(routing.RouterOptionDestinations, value.WAN.NATDestinations) {
		t.Fatalf("routing = %+v", routing)
	}
	missing := leaseRoutingFromConfiguration(filepath.Join(t.TempDir(), "missing.json"), config.RoutesNone)
	if !reflect.DeepEqual(missing, network.LeaseRouting{Policy: config.RoutesNone}) {
		t.Fatalf("fallback routing = %+v", missing)
	}
}
