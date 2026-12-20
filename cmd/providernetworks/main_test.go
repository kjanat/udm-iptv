package main

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/filemode"
)

const liteRows = `{"network":"10.20.0.0/16","asn":"AS1136","as_name":"KPN B.V.","country_code":"NL"}
{"network":"10.10.0.0/16","asn":"AS1136","as_name":"KPN B.V.","country_code":"NL"}
{"network":"2001:db8::/32","asn":"AS1136","as_name":"KPN B.V.","country_code":"NL"}
{"network":"10.30.0.0/16","asn":"AS64496","as_name":"Elsewhere","country_code":"XX"}
{"network":"10.40.1.0/24","asn":"AS206238","as_name":"Freedom Internet BV","country_code":"NL"}
{"network":"10.10.0.0/16","asn":"AS1136","as_name":"KPN B.V.","country_code":"BE"}
{"network":"10.50.0.7","asn":"AS206238","as_name":"Freedom Internet BV","country_code":"NL"}
`

func gzipped(t *testing.T, text string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := gzip.NewWriter(&buffer)
	if _, err := writer.Write([]byte(text)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	return buffer.Bytes()
}

func TestExtractKeepsCatalogSystemsSortedAndDeduplicated(t *testing.T) {
	t.Parallel()
	networks, err := extract(bytes.NewReader(gzipped(t, liteRows)), map[string]bool{"AS1136": true, "AS206238": true})
	if err != nil {
		t.Fatal(err)
	}
	want := []config.ProviderNetwork{
		{ASN: "AS1136", Prefix: netip.MustParsePrefix("10.10.0.0/16")},
		{ASN: "AS1136", Prefix: netip.MustParsePrefix("10.20.0.0/16")},
		{ASN: "AS1136", Prefix: netip.MustParsePrefix("2001:db8::/32")},
		{ASN: "AS206238", Prefix: netip.MustParsePrefix("10.40.1.0/24")},
		{ASN: "AS206238", Prefix: netip.MustParsePrefix("10.50.0.7/32")},
	}
	if len(networks) != len(want) {
		t.Fatalf("networks = %v", networks)
	}
	for index := range want {
		if networks[index] != want[index] {
			t.Fatalf("network %d = %v, want %v", index, networks[index], want[index])
		}
	}
}

func TestExtractRejectsCatalogSystemsWithoutPrefixes(t *testing.T) {
	t.Parallel()
	catalogSystems := map[string]bool{"AS1136": true, "AS206238": true, "AS64511": true, "AS64510": true}
	_, err := extract(bytes.NewReader(gzipped(t, liteRows)), catalogSystems)
	if !errors.Is(err, errCatalogSystemsWithoutPrefixes) || !strings.HasSuffix(err.Error(), ": AS64510, AS64511") {
		t.Fatalf("catalog systems without prefixes: %v", err)
	}
}

func TestExtractRejectsAnEmptyLiteDatabase(t *testing.T) {
	t.Parallel()
	if _, err := extract(bytes.NewReader(gzipped(t, "")), map[string]bool{"AS1136": true}); !errors.Is(err, errLiteDatabaseHasNoRows) {
		t.Fatal("accepted a Lite database without rows")
	}
}

func TestExtractRejectsUnrecognizedAutonomousSystemFields(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]string{
		"bare number string": `{"network":"10.10.0.0/16","asn":"1136"}`,
		"json number":        `{"network":"10.10.0.0/16","asn":1136}`,
		"missing field":      `{"network":"10.10.0.0/16"}`,
		"leading zero":       `{"network":"10.10.0.0/16","asn":"AS01136"}`,
	} {
		_, err := extract(bytes.NewReader(gzipped(t, liteRows+row+"\n")), map[string]bool{"AS1136": true, "AS206238": true})
		if !errors.Is(err, errUnrecognizedAutonomousSystemField) || !strings.Contains(err.Error(), "row 8 of the Lite database") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestExtractSkipsRowsWithANullAutonomousSystem(t *testing.T) {
	t.Parallel()
	rows := `{"network":"10.60.0.0/16","asn":null,"as_name":null,"as_domain":null}` + "\n" + liteRows
	networks, err := extract(bytes.NewReader(gzipped(t, rows)), map[string]bool{"AS1136": true, "AS206238": true})
	if err != nil || len(networks) != 5 {
		t.Fatalf("networks = %v, %v", networks, err)
	}
}

func TestEncodeIsReproducibleAndParses(t *testing.T) {
	t.Parallel()
	networks := []config.ProviderNetwork{{ASN: "AS1136", Prefix: netip.MustParsePrefix("10.10.0.0/16")}}
	first, err := encode(networks)
	if err != nil {
		t.Fatal(err)
	}
	second, err := encode(networks)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("encoding differs between runs")
	}
	parsed, err := config.ParseProviderNetworks(first)
	if err != nil || len(parsed) != 1 || parsed[0] != networks[0] {
		t.Fatalf("parsed = %v, %v", parsed, err)
	}
}

func liteRowsForEveryOtherCatalogSystem(t *testing.T) (string, int) {
	t.Helper()
	var rows strings.Builder
	count := 0
	for asn := range catalogSystems(config.DefaultCatalog()) {
		if asn == "AS1136" || asn == "AS206238" {
			continue
		}
		count++
		fmt.Fprintf(&rows, `{"network":"10.100.%d.0/24","asn":%q}`+"\n", count, asn)
	}

	return rows.String(), count
}

func TestRunWritesTheTableAndReportsCounts(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	input := filepath.Join(directory, "lite.json.gz")
	otherRows, otherCount := liteRowsForEveryOtherCatalogSystem(t)
	if err := atomicfile.Write(input, gzipped(t, liteRows+otherRows), filemode.PrivateFile); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(directory, "networks.txt.gz")
	var log strings.Builder
	if err := run([]string{"-input", input, "-output", output}, &log); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	total := 5 + otherCount
	networks, err := config.ParseProviderNetworks(data)
	if err != nil || len(networks) != total {
		t.Fatalf("networks = %v, %v", networks, err)
	}
	if !strings.Contains(log.String(), "AS1136 3 prefixes\n") || !strings.Contains(log.String(), fmt.Sprintf("%d prefixes in total\n", total)) {
		t.Fatalf("report:\n%s", log.String())
	}
}

func TestRunWritesNothingWhenACatalogSystemHasNoPrefixes(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	input := filepath.Join(directory, "lite.json.gz")
	if err := atomicfile.Write(input, gzipped(t, liteRows), filemode.PrivateFile); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(directory, "networks.txt.gz")
	var log strings.Builder
	if err := run([]string{"-input", input, "-output", output}, &log); !errors.Is(err, errCatalogSystemsWithoutPrefixes) || !strings.Contains(err.Error(), "AS3320") {
		t.Fatalf("run with catalog systems absent from the input: %v", err)
	}
	if _, err := os.Stat(output); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("output written: %v", err)
	}
}
