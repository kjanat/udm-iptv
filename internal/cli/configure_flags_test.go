package cli

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/ui"
)

// flagsHandledOutsideTable are applied by apply and applyReporting themselves.
var flagsHandledOutsideTable = map[string]bool{
	"profile":   true,
	"telemetry": true,
}

func identitySeed(value config.Config) config.Config { return value }

func boundConfigureFlags() (*configureFlags, *cobra.Command) {
	flags := &configureFlags{telemetry: config.Default().Telemetry, seed: identitySeed}
	command := &cobra.Command{Use: commandConfigure}
	flags.bind(command)

	return flags, command
}

func TestEveryConfigureFlagReachesTheConfiguration(t *testing.T) {
	t.Parallel()
	flags, command := boundConfigureFlags()
	value := config.Default()
	table := map[string]bool{}
	for _, field := range flags.overrides(&value) {
		if table[field.name] {
			t.Errorf("override %q is listed twice", field.name)
		}
		table[field.name] = true
	}
	command.Flags().VisitAll(func(flag *pflag.Flag) {
		if !flagsHandledOutsideTable[flag.Name] && !table[flag.Name] {
			t.Errorf("--%s is bound but never written to the configuration", flag.Name)
		}
	})
	for name := range table {
		if command.Flags().Lookup(name) == nil {
			t.Errorf("override %q matches no bound flag", name)
		}
	}
}

// distinctValue returns a value that differs from the flag's own default, so
// setting it always registers as changed.
func distinctValue(flag *pflag.Flag) string {
	switch flag.Value.Type() {
	case "bool":
		if flag.DefValue == "false" {
			return "true"
		}

		return "false"
	case "int":
		return "7"
	case "float64":
		return "0.25"
	case "stringSlice":
		return "alpha,beta"
	default:
		return "distinct-" + flag.Name
	}
}

// applyOneFlag sets a single flag and returns the resulting configuration.
func defaultWithEveryReportingCategorySelected() config.Config {
	value := config.Default()
	value.Telemetry.Errors, value.Telemetry.Logs, value.Telemetry.Metrics = true, true, true
	value.Telemetry.Tracing, value.Telemetry.Presets, value.Telemetry.NetworkIdentity = true, true, true

	return value
}

func applyOneFlag(t *testing.T, name string) string {
	t.Helper()
	flags, command := boundConfigureFlags()
	flag := command.Flags().Lookup(name)
	if err := command.Flags().Set(name, distinctValue(flag)); err != nil {
		t.Fatalf("set --%s: %v", name, err)
	}
	value := defaultWithEveryReportingCategorySelected()
	if err := flags.apply(command, &value); err != nil {
		t.Fatalf("apply --%s: %v", name, err)
	}
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

// igmpproxy queries with IGMPv2 whatever is asked, so asking for anything
// else is an error and a plain igmpproxy choice records version 2.
func TestConfigureIGMPVersionFollowsTheProxy(t *testing.T) {
	t.Parallel()
	flags, command := boundConfigureFlags()
	for name, setting := range map[string]string{"proxy": config.ProxyIgmpproxy, "igmp-version": "3", "proxy-source": "0.0.0.0/0"} {
		if err := command.Flags().Set(name, setting); err != nil {
			t.Fatal(err)
		}
	}
	value := config.Default()
	if err := flags.apply(command, &value); !errors.Is(err, errIGMPVersionIgmpproxy) {
		t.Fatalf("IGMPv3 accepted for igmpproxy: %v", err)
	}
	flags, command = boundConfigureFlags()
	if err := command.Flags().Set("proxy", config.ProxyIgmpproxy); err != nil {
		t.Fatal(err)
	}
	value = config.Default()
	if err := flags.apply(command, &value); err != nil || value.Proxy.IGMPVersion != config.IgmpproxyIGMPVersion {
		t.Fatalf("igmpproxy recorded IGMPv%d, %v", value.Proxy.IGMPVersion, err)
	}
}

// TestConfigureOverridesWriteDistinctFields catches a table row wired to the
// wrong field: two rows writing one field produce the same configuration.
func TestConfigureOverridesWriteDistinctFields(t *testing.T) {
	t.Parallel()
	flags, _ := boundConfigureFlags()
	value := defaultWithEveryReportingCategorySelected()
	baseline, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, field := range flags.overrides(&value) {
		result := applyOneFlag(t, field.name)
		if result == string(baseline) {
			t.Errorf("--%s changed nothing", field.name)

			continue
		}
		if owner, taken := seen[result]; taken {
			t.Errorf("--%s and --%s write the same field", owner, field.name)

			continue
		}
		seen[result] = field.name
	}
}

// A fresh console starts from the KPN profile so the wizard has something to
// show. Selecting custom must not turn that draft into a saved KPN setup.
func TestFreshCustomProfileDoesNotInheritKPN(t *testing.T) {
	t.Parallel()
	command := &cobra.Command{Use: "configure"}
	flags := &configureFlags{telemetry: config.Default().Telemetry, seed: identitySeed}
	flags.bind(command)
	if err := command.Flags().Set("profile", "custom"); err != nil {
		t.Fatal(err)
	}
	kpn := config.DefaultKPN()
	if kpn.WAN.VLAN != config.DefaultKPNVLAN || len(kpn.WAN.NATDestinations) == 0 {
		t.Fatal("the KPN profile is empty, so this asserts nothing")
	}
	value := startingPoint(command, kpn, true, flags.seed)
	if err := flags.apply(command, &value); err != nil {
		t.Fatal(err)
	}
	if value.Profile != "custom" {
		t.Fatalf("profile = %q", value.Profile)
	}
	if value.WAN.VLAN == config.DefaultKPNVLAN || len(value.WAN.NATDestinations) != 0 || len(value.WAN.DHCPOptions) != 0 {
		t.Fatalf("fresh custom inherited KPN settings: %#v", value.WAN)
	}
}

// Custom on a configured console means "these settings, no provider profile",
// so it must keep what is already saved.
func TestExistingCustomProfileKeepsSavedSettings(t *testing.T) {
	t.Parallel()
	command := &cobra.Command{Use: "configure"}
	flags := &configureFlags{telemetry: config.Default().Telemetry, seed: identitySeed}
	flags.bind(command)
	if err := command.Flags().Set("profile", "custom"); err != nil {
		t.Fatal(err)
	}
	saved := config.DefaultKPN()
	saved.WAN.VLAN = 101
	saved.WAN.NATDestinations = []string{"198.51.100.0/24"}
	value := startingPoint(command, saved, false, flags.seed)
	if err := flags.apply(command, &value); err != nil {
		t.Fatal(err)
	}
	if value.WAN.VLAN != 101 || !slices.Equal(value.WAN.NATDestinations, []string{"198.51.100.0/24"}) {
		t.Fatalf("custom wiped a saved configuration: %#v", value.WAN)
	}
}

func TestEveryFlagFieldIsAWizardField(t *testing.T) {
	t.Parallel()
	flags, command := boundConfigureFlags()
	value := config.Default()
	known := ui.FieldKeys()
	for _, field := range flags.settings(&value) {
		if field.field == "" {
			continue
		}
		if !slices.Contains(known, field.field) {
			t.Errorf("--%s points at wizard field %q, which the form never asks", field.name, field.field)
		}
	}
	for _, name := range []string{"dhcp", "wan-vlan", "profile"} {
		if err := command.Flags().Set(name, distinctValue(command.Flags().Lookup(name))); err != nil {
			t.Fatal(err)
		}
	}
	if got := flags.answered(command, &value); !slices.Equal(got, ui.Answered{"profile", "vlan", "dhcp"}) {
		t.Fatalf("answered = %q", got)
	}
}

func TestProfileFlagDetectsTheWANPortUnderAProviderInterface(t *testing.T) {
	t.Parallel()
	command := &cobra.Command{Use: commandConfigure}
	flags := &configureFlags{telemetry: config.Default().Telemetry, seed: func(value config.Config) config.Config {
		value.WAN.Interface = "eth8"

		return value
	}}
	flags.bind(command)
	if err := command.Flags().Set("profile", config.ProfileKPN); err != nil {
		t.Fatal(err)
	}
	value, err := config.FromProfile("magentatv", config.DefaultKPN())
	if err != nil {
		t.Fatal(err)
	}
	if value.WAN.Interface != "ppp0" {
		t.Fatalf("MagentaTV runs on %q, so this asserts nothing", value.WAN.Interface)
	}
	if err := flags.apply(command, &value); err != nil {
		t.Fatal(err)
	}
	if value.WAN.Interface != "eth8" {
		t.Fatalf("KPN after MagentaTV runs on %q, want the detected eth8", value.WAN.Interface)
	}
}

func TestPostTVProfileFlagKeepsTheSelectedWANPort(t *testing.T) {
	t.Parallel()
	for _, override := range []string{"", "eth3.35"} {
		flags, command := boundConfigureFlags()
		if err := command.Flags().Set("profile", "posttv"); err != nil {
			t.Fatal(err)
		}
		want := "eth9.35"
		if override != "" {
			if err := command.Flags().Set("wan-interface", override); err != nil {
				t.Fatal(err)
			}
			want = override
		}
		value := config.DefaultKPN()
		value.WAN.Interface = "eth9"
		if err := flags.apply(command, &value); err != nil {
			t.Fatal(err)
		}
		if value.WAN.Interface != want {
			t.Errorf("PostTV WAN = %s with override %q, want %s", value.WAN.Interface, override, want)
		}
	}
}
