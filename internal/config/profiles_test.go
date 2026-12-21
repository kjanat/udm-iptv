package config

import (
	"encoding/json"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestEmbeddedProfilesParse(t *testing.T) {
	t.Parallel()
	parsed, err := ParseCatalog(embeddedCatalog)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"bt", "init7", "kpn", "magentatv", "meo", "posttv", "solcon", "swisscom", "telenor", "telialt", "tweak", "vivo", "vivogvt"} {
		if _, found := parsed.Profile(id); !found {
			t.Errorf("profile %q missing", id)
		}
	}
	kpn, _ := parsed.Profile("kpn")
	if kpn.Config.WAN.Interface != "" || kpn.Config.WAN.VLANInterface != "iptv" || kpn.Config.Proxy.Program != "improxy" {
		t.Fatalf("base not applied: %#v", kpn.Config)
	}
	if kpn.Config.Telemetry != defaultTelemetry() {
		t.Fatal("base telemetry not applied")
	}
}

const validProfileDocument = `{
  "schemaVersion": 1,
  "countries": {"XX": {"name": "Example", "localName": "Example"}},
  "providers": {"acme": {"name": "ACME", "countries": ["XX"], "profiles": ["acme"]}},
  "profiles": {
    "acme": {
      "name": "ACME",
      "wan": {"vlan": 4, "dhcp": true, "natDestinations": ["10.0.0.0/8"]},
      "sourceRanges": ["198.51.100.0/24"]
    }
  }
}`

type profileEdit = func(document, profile, wan map[string]any)

func providerOf(document map[string]any) map[string]any {
	providers, _ := document["providers"].(map[string]any)
	provider, _ := providers["acme"].(map[string]any)

	return provider
}

func editedProfileDocument(t *testing.T, edit profileEdit) []byte {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal([]byte(validProfileDocument), &document); err != nil {
		t.Fatal(err)
	}
	profiles, _ := document["profiles"].(map[string]any)
	profile, _ := profiles["acme"].(map[string]any)
	wan, _ := profile["wan"].(map[string]any)
	edit(document, profile, wan)
	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}

	return encoded
}

func TestCatalogNavigation(t *testing.T) {
	t.Parallel()
	catalog := DefaultCatalog()
	if got := len(catalog.ProvidersIn("NL")); got != 5 {
		t.Fatalf("NL providers = %d", got)
	}
	if got := catalog.ProfilesOf("vivo"); len(got) != 2 || got[0].ID != "vivo" || got[1].ID != "vivogvt" {
		t.Fatalf("vivo profiles = %v", got)
	}
	if country, provider, found := catalog.Locate("kpn"); !found || country != "NL" || provider != "kpn" {
		t.Fatalf("locate kpn = %s %s %v", country, provider, found)
	}
	if _, _, found := catalog.Locate("custom"); found {
		t.Fatal("custom located")
	}
}

func TestProfileSchemaAcceptsMinimalProfile(t *testing.T) {
	t.Parallel()
	if _, err := ParseCatalog([]byte(validProfileDocument)); err != nil {
		t.Fatal(err)
	}
}

func TestProfileSchemaRejects(t *testing.T) {
	t.Parallel()
	for name, edit := range profileSchemaRejections() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := ParseCatalog(editedProfileDocument(t, edit)); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func profileSchemaRejections() map[string]profileEdit {
	return map[string]profileEdit{
		"unknown top-level key": func(d, _, _ map[string]any) { d["extra"] = true },
		"schema version":        func(d, _, _ map[string]any) { d["schemaVersion"] = 2 },
		"reserved id custom":    func(d, p, _ map[string]any) { d["profiles"] = map[string]any{"custom": p} },
		"uppercase id":          func(d, p, _ map[string]any) { d["profiles"] = map[string]any{"Acme": p} },
		"missing countries":     func(d, _, _ map[string]any) { delete(d, "countries") },
		"lowercase country": func(d, _, _ map[string]any) {
			d["countries"] = map[string]any{"xx": map[string]any{"name": "E", "localName": "E"}}
		},
		"country without name":      func(d, _, _ map[string]any) { d["countries"] = map[string]any{"XX": map[string]any{"localName": "E"}} },
		"provider unknown key":      func(d, _, _ map[string]any) { providerOf(d)["logo"] = "x" },
		"provider no profiles":      func(d, _, _ map[string]any) { providerOf(d)["profiles"] = []string{} },
		"provider dangling profile": func(d, _, _ map[string]any) { providerOf(d)["profiles"] = []string{"nope"} },
		"provider dangling country": func(d, _, _ map[string]any) { providerOf(d)["countries"] = []string{"ZZ"} },
		"provider bare AS number":   func(d, _, _ map[string]any) { providerOf(d)["asns"] = []string{"1136"} },
		"provider empty asns":       func(d, _, _ map[string]any) { providerOf(d)["asns"] = []string{} },
		"orphan profile": func(d, p, _ map[string]any) {
			profiles, _ := d["profiles"].(map[string]any)
			profiles["orphan"] = p
		},
		"orphan country": func(d, _, _ map[string]any) {
			countries, _ := d["countries"].(map[string]any)
			countries["ZZ"] = map[string]any{"name": "Z", "localName": "Z"}
		},
		"unknown profile key":  func(_, p, _ map[string]any) { p["igmp"] = 3 },
		"missing sourceRanges": func(_, p, _ map[string]any) { delete(p, "sourceRanges") },
		"empty sourceRanges":   func(_, p, _ map[string]any) { p["sourceRanges"] = []string{} },
		"duplicate sources":    func(_, p, _ map[string]any) { p["sourceRanges"] = []string{"10.0.0.0/8", "10.0.0.0/8"} },
		"padded name":          func(_, p, _ map[string]any) { p["name"] = " ACME" },
		"host without prefix":  func(_, _, w map[string]any) { w["natDestinations"] = []string{"10.0.0.1"} },
		"octet out of range":   func(_, _, w map[string]any) { w["natDestinations"] = []string{"256.0.0.0/8"} },
		"prefix too long":      func(_, _, w map[string]any) { w["natDestinations"] = []string{"10.0.0.0/33"} },
		"ipv6":                 func(_, _, w map[string]any) { w["natDestinations"] = []string{"::/0"} },
		"unknown dhcpRoutes":   func(_, _, w map[string]any) { w["dhcpRoutes"] = "everything" },
		"vlan too high":        func(_, _, w map[string]any) { w["vlan"] = 4095 },
		"vlan negative":        func(_, _, w map[string]any) { w["vlan"] = -1 },
		"vlan float":           func(_, _, w map[string]any) { w["vlan"] = 4.5 },
		"vlan string":          func(_, _, w map[string]any) { w["vlan"] = "4" },
		"missing dhcp":         func(_, _, w map[string]any) { delete(w, "dhcp") },
		"dhcp with static":     func(_, _, w map[string]any) { w["staticAddress"] = "10.0.0.2/24" },
		"static with options": func(_, _, w map[string]any) {
			w["dhcp"] = false
			w["dhcpOptions"] = []string{"-O", "staticroutes"}
		},
		"empty dhcpOptions":  func(_, _, w map[string]any) { w["dhcpOptions"] = []string{} },
		"shell in option":    func(_, _, w map[string]any) { w["dhcpOptions"] = []string{"$(id)"} },
		"vlan mac in wan":    func(_, _, w map[string]any) { w["vlanMAC"] = "00:11:22:33:44:55" },
		"interface with dot": func(_, _, w map[string]any) { w["interface"] = ".hidden" },
		"interface too long": func(_, _, w map[string]any) { w["interface"] = strings.Repeat("e", 16) },
	}
}

func TestParseProfilesRejectsMalformedJSON(t *testing.T) {
	t.Parallel()
	if _, err := ParseCatalog([]byte("{")); err == nil {
		t.Fatal("accepted")
	}
}

// RFC 1112 section 6.2 forbids a host group address in the source field, so a
// group can never match a sender and igmpproxy's altnet cannot use one.
func TestNoProfileTreatsAMulticastGroupAsASource(t *testing.T) {
	t.Parallel()
	for _, profile := range Profiles() {
		for _, prefix := range profile.Config.Proxy.SourceRanges {
			parsed, err := netip.ParsePrefix(prefix)
			if err != nil {
				t.Errorf("profile %s: source %q does not parse", profile.ID, prefix)

				continue
			}
			if parsed.Addr().IsMulticast() {
				t.Errorf("profile %s lists the group %q as a source", profile.ID, prefix)
			}
		}
	}
}

// Legacy IPTV_WAN_RANGES drove NAT and altnet together, so a migrating
// configuration still carries the groups the catalog no longer does.
func TestInferLegacyProfileIgnoresMulticastGroups(t *testing.T) {
	t.Parallel()
	telenor, found := ProfileByID("telenor")
	if !found {
		t.Fatal("the telenor profile is missing")
	}
	legacy := telenor.Config
	legacy.WAN.NATDestinations = append([]string{"224.0.0.0/4"}, telenor.Config.Proxy.SourceRanges...)
	got, ok := InferLegacyProfile(legacy)
	if !ok || got != "telenor" {
		t.Fatalf("legacy ranges with a group inferred %q (found %v)", got, ok)
	}
}

func TestProviderByPointerNameMatchesLabelBoundaries(t *testing.T) {
	t.Parallel()
	catalog := DefaultCatalog()
	for name, want := range map[string]string{"customer.kpn.net.": "kpn", "KPN.NET": "kpn", "host.bluewin.ch": "swisscom", "dsl.btcentralplus.com": "bt"} {
		provider, found := catalog.ProviderByPointerName(name)
		if !found || provider.ID != want {
			t.Errorf("%s -> %q, %v; want %s", name, provider.ID, found, want)
		}
	}
	for _, name := range []string{"notkpn.net", "kpn.net.attacker.invalid", "", "example.com"} {
		if provider, found := catalog.ProviderByPointerName(name); found {
			t.Errorf("%s matched %s", name, provider.ID)
		}
	}
	for _, provider := range catalog.Providers {
		for _, suffix := range provider.PTRSuffixes {
			if owner, _ := catalog.ProviderByPointerName(suffix); owner.ID != provider.ID {
				t.Errorf("suffix %s of %s resolves to %s", suffix, provider.ID, owner.ID)
			}
		}
	}
}

// Providers without a dictated WAN keep the console's selected interfaces.
func TestApplyKeepsTheConsoleInterfaces(t *testing.T) {
	t.Parallel()
	catalog := DefaultCatalog()
	current := DefaultKPN()
	current.Profile = ProfileCustom
	current.WAN.Interface = "eth9"
	current.LAN.Interfaces = []string{"br20", "br30"}
	applied, err := catalog.Apply("tweak", current)
	if err != nil {
		t.Fatal(err)
	}
	if applied.Profile != "tweak" || applied.WAN.Interface != "eth9" || !slices.Equal(applied.LAN.Interfaces, []string{"br20", "br30"}) {
		t.Fatalf("applied %#v", applied)
	}
	tweak, _ := catalog.Profile("tweak")
	if applied.WAN.VLAN != tweak.Config.WAN.VLAN {
		t.Fatalf("VLAN %d, want the profile's %d", applied.WAN.VLAN, tweak.Config.WAN.VLAN)
	}
}

func TestApplyKeepsProviderDictatedWAN(t *testing.T) {
	t.Parallel()
	current := DefaultKPN()
	current.WAN.Interface = "eth9"
	current.LAN.Interfaces = []string{"br20"}
	current.Telemetry = current.Telemetry.WithRecordedReportingAnswer(false)
	for profile, want := range map[string]string{"magentatv": "ppp0", "posttv": "eth9.35"} {
		applied, err := DefaultCatalog().Apply(profile, current)
		if err != nil {
			t.Fatal(err)
		}
		if applied.WAN.Interface != want || !slices.Equal(applied.LAN.Interfaces, current.LAN.Interfaces) || applied.Telemetry.Enabled {
			t.Errorf("%s applied settings = %+v", profile, applied)
		}
	}
}

// A profile without its own interface runs on the physical port under the
// previous profile's uplink, and a fixed provider interface leaves the port
// to detection.
func TestApplyMovesOffTheProviderInterfaceOfThePreviousProfile(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ from, uplink, want string }{
		{"posttv", "eth9.35", "eth9"},
		{"magentatv", "ppp0", ""},
		{"kpn", "eth9", "eth9"},
		{ProfileCustom, "ppp1", "ppp1"},
	} {
		current, err := DefaultCatalog().Apply(test.from, DefaultKPN())
		if err != nil {
			t.Fatal(err)
		}
		current.WAN.Interface = test.uplink
		applied, err := DefaultCatalog().Apply("kpn", current)
		if err != nil {
			t.Fatal(err)
		}
		if applied.WAN.Interface != test.want {
			t.Errorf("KPN after %s on %s runs on %q, want %q", test.from, test.uplink, applied.WAN.Interface, test.want)
		}
	}
}

func kpnWithSiteSettingsChosenByTheUser() Config {
	value := withPorts(DefaultKPN())
	value.WAN.Interface = "eth9"
	value.WAN.VLANInterface = "iptv4"
	value.WAN.VLANMAC = "02:00:5e:10:00:01"
	value.WAN.StaticRoutes = []string{"198.51.100.0/24"}
	value.Proxy.QuickLeave = true
	value.Proxy.Debug = true
	value.Proxy.MLDVersion = MaxMLDVersion
	value.Proxy.IGMPVersion = 2

	return value
}

func TestApplyKeepsTheSiteSettingsOfTheUserAcrossAProfileSwitch(t *testing.T) {
	t.Parallel()
	for _, program := range []string{ProxyImproxy, ProxyIgmpproxy} {
		current := kpnWithSiteSettingsChosenByTheUser()
		if program == ProxyIgmpproxy {
			current.Proxy.Program, current.Proxy.MLDVersion = ProxyIgmpproxy, 0
		}
		applied, err := DefaultCatalog().Apply("vivo", current)
		if err != nil {
			t.Fatal(err)
		}
		if err := applied.Validate(); err != nil {
			t.Fatalf("applied configuration is invalid: %v", err)
		}
		want := current.Clone()
		want.Profile = "vivo"
		want.WAN.VLAN = 20
		want.WAN.DHCPOptions = []string{"-O", "staticroutes", "-V", "IPTV_RG"}
		want.WAN.NATDestinations = []string{"172.28.0.0/14", "201.0.52.0/23", "200.161.71.0/24", "177.16.0.0/16"}
		want.Proxy.SourceRanges = want.WAN.NATDestinations
		if !reflect.DeepEqual(applied, want) {
			t.Errorf("%s: applied %+v, want %+v", program, applied, want)
		}
	}
}

func TestApplyNamesTheVLANInterfaceWhenTheUserLeftItEmpty(t *testing.T) {
	t.Parallel()
	current := withPorts(Default())
	current.WAN.VLANInterface = ""
	applied, err := DefaultCatalog().Apply(ProfileKPN, current)
	if err != nil {
		t.Fatal(err)
	}
	if applied.WAN.VLANInterface != "iptv" {
		t.Fatalf("VLAN interface = %q, want the profile's iptv", applied.WAN.VLANInterface)
	}
	if err := applied.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestApplyKeepsEverySettingForCustomAndLegacy(t *testing.T) {
	t.Parallel()
	for _, id := range []string{ProfileCustom, profileLegacy} {
		current := kpnWithSiteSettingsChosenByTheUser()
		current.WAN.VLAN = 100
		applied, err := DefaultCatalog().Apply(id, current)
		if err != nil {
			t.Fatal(err)
		}
		want := current.Clone()
		want.Profile = id
		if !reflect.DeepEqual(applied, want) {
			t.Errorf("%s applied %+v, want %+v", id, applied, want)
		}
		if replaced := DefaultCatalog().SettingsReplacedByProfile(id, current, applied); replaced != nil {
			t.Errorf("%s replaced %v", id, replaced)
		}
	}
}

func applyAndListTheReplacedSettings(t *testing.T, id string, before Config) []SettingReplacedByProfile {
	t.Helper()
	after, err := DefaultCatalog().Apply(id, before)
	if err != nil {
		t.Fatal(err)
	}

	return DefaultCatalog().SettingsReplacedByProfile(id, before, after)
}

func TestSettingsReplacedByProfileNamesTheValuesTheUserChose(t *testing.T) {
	t.Parallel()
	before := kpnWithSiteSettingsChosenByTheUser()
	before.WAN.VLAN = 100
	before.WAN.NATDestinations = []string{"198.51.100.0/24"}
	replaced := applyAndListTheReplacedSettings(t, "solcon", before)
	want := []SettingReplacedByProfile{
		{Profile: "solcon", Setting: "VLAN ID", ChosenByTheUser: "100", SetByTheProfile: "4"},
		{Profile: "solcon", Setting: "NAT destinations", ChosenByTheUser: "198.51.100.0/24", SetByTheProfile: "10.0.0.0/8, 10.252.0.0/16, 10.253.0.0/16, 217.166.0.0/16"},
	}
	if !slices.Equal(replaced, want) {
		t.Fatalf("replaced = %+v, want %+v", replaced, want)
	}
	if notice := replaced[0].String(); notice != "Profile solcon changes the VLAN ID from 100 to 4." {
		t.Fatalf("notice = %q", notice)
	}
}

func TestSettingsReplacedByProfileLeavesOutTheValuesOfThePreviousProfile(t *testing.T) {
	t.Parallel()
	if replaced := applyAndListTheReplacedSettings(t, "vivo", kpnWithSiteSettingsChosenByTheUser()); replaced != nil {
		t.Fatalf("replaced = %+v, want nothing", replaced)
	}
}

func TestSettingsReplacedByProfileTreatsEveryValueOfACustomConfigurationAsChosen(t *testing.T) {
	t.Parallel()
	replaced := applyAndListTheReplacedSettings(t, ProfileKPN, withPorts(Default()))
	want := []SettingReplacedByProfile{
		{Profile: ProfileKPN, Setting: "VLAN ID", ChosenByTheUser: "0", SetByTheProfile: "4"},
		{Profile: ProfileKPN, Setting: "DHCP", ChosenByTheUser: "off", SetByTheProfile: "on"},
		{Profile: ProfileKPN, Setting: "DHCP options", ChosenByTheUser: "none", SetByTheProfile: "-O staticroutes -V IPTV_RG"},
		{Profile: ProfileKPN, Setting: "NAT destinations", ChosenByTheUser: "none", SetByTheProfile: "213.75.0.0/16, 217.166.0.0/16, 195.121.0.0/16"},
		{Profile: ProfileKPN, Setting: "multicast sources", ChosenByTheUser: "none", SetByTheProfile: "213.75.0.0/16, 217.166.0.0/16, 195.121.0.0/16"},
	}
	if !slices.Equal(replaced, want) {
		t.Fatalf("replaced = %+v, want %+v", replaced, want)
	}
}

func TestSettingsReplacedByProfileNamesAWANPortReplacedByAProviderInterface(t *testing.T) {
	t.Parallel()
	onMagentaTV, err := DefaultCatalog().Apply("magentatv", withPorts(DefaultKPN()))
	if err != nil {
		t.Fatal(err)
	}
	customOnPPP0 := withPorts(Default())
	customOnPPP0.WAN.Interface = "ppp0"
	customOnPPP0.WAN.NATDestinations = onMagentaTV.WAN.NATDestinations
	customOnPPP0.Proxy.SourceRanges = onMagentaTV.Proxy.SourceRanges
	for _, test := range []struct {
		name, profile string
		before        Config
		want          []SettingReplacedByProfile
	}{
		{"kpn port to magentatv", "magentatv", kpnWithSiteSettingsChosenByTheUser(), []SettingReplacedByProfile{{Profile: "magentatv", Setting: "WAN interface", ChosenByTheUser: "eth9", SetByTheProfile: "ppp0"}}},
		{"kpn port to posttv", "posttv", kpnWithSiteSettingsChosenByTheUser(), nil},
		{"magentatv again", "magentatv", onMagentaTV, nil},
		{"custom on ppp0 to magentatv", "magentatv", customOnPPP0, nil},
	} {
		if replaced := applyAndListTheReplacedSettings(t, test.profile, test.before); !slices.Equal(replaced, test.want) {
			t.Errorf("%s: replaced = %+v, want %+v", test.name, replaced, test.want)
		}
	}
}

func TestPostTVUsesTheSelectedWANPort(t *testing.T) {
	t.Parallel()
	for currentWAN, want := range map[string]string{
		"eth4": "eth4.35", "eth9": "eth9.35", "eth9.6": "eth9.35", "eth9.35": "eth9.35",
	} {
		current := DefaultKPN()
		current.WAN.Interface = currentWAN
		applied, err := DefaultCatalog().Apply("posttv", current)
		if err != nil {
			t.Fatal(err)
		}
		if applied.WAN.Interface != want || applied.WAN.VLAN != 0 || applied.WAN.StaticAddress != "10.10.10.10/32" {
			t.Errorf("PostTV on %s = %+v, want existing %s", currentWAN, applied.WAN, want)
		}
	}
}

func TestTeliaLithuaniaRoutesOnlyItsNATDestinations(t *testing.T) {
	t.Parallel()
	telia, found := ProfileByID("telialt")
	if !found {
		t.Fatal("the telialt profile is missing")
	}
	if telia.Config.WAN.VLAN != 6 || telia.Config.WAN.DHCPRoutes != RoutesNATDestinations {
		t.Fatalf("vlan %d with dhcpRoutes %q", telia.Config.WAN.VLAN, telia.Config.WAN.DHCPRoutes)
	}
	if want := []string{"10.0.0.0/8", "85.206.131.0/24"}; !slices.Equal(telia.Config.WAN.NATDestinations, want) {
		t.Fatalf("natDestinations = %q, want %q", telia.Config.WAN.NATDestinations, want)
	}
}
