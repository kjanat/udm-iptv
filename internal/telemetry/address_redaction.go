package telemetry

import (
	"bytes"
	"compress/gzip"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/getsentry/sentry-go/attribute"

	"github.com/kjanat/udm-iptv/internal/config"
)

const (
	addressClassPrivateIPv4    = "private-ip"
	addressClassCarrierNATIPv4 = "carrier-nat-ip"
	addressClassLinkLocalIPv4  = "link-local-ip"
	addressClassMulticastIPv4  = "multicast-group"
	addressClassPublicIPv4     = "public-ip"
	addressClassIPv6           = "ipv6-address"
	addressClassMAC            = "mac"
	addressFragmentPlaceholder = "<address-fragment>"
)

const (
	longestAddressLiteral       = 59
	fewestSeparatorsInAnAddress = 2
	ipv4OctetCount              = 4
	ipv4OctetDigitLimit         = 3
	ipv4OctetMaximum            = 255
	decimalBase                 = 10
	ipv4ThisNetworkFirstOctet   = 0
	ipv4LoopbackFirstOctet      = 127
	ipv4NetmaskFirstOctet       = 255
)

var carrierNATPrefix = netip.MustParsePrefix("100.64.0.0/10")

type reportAddressAliases struct {
	aliasByClassAndAddress map[string]string
	aliasCountByClass      map[string]int
}

func newReportAddressAliases() *reportAddressAliases {
	return &reportAddressAliases{aliasByClassAndAddress: make(map[string]string), aliasCountByClass: make(map[string]int)}
}

func (aliases *reportAddressAliases) aliasFor(class, normalizedAddress string) string {
	key := class + " " + normalizedAddress
	if alias, known := aliases.aliasByClassAndAddress[key]; known {
		return alias
	}
	aliases.aliasCountByClass[class]++
	alias := "<" + class + "-" + strconv.Itoa(aliases.aliasCountByClass[class]) + ">"
	aliases.aliasByClassAndAddress[key] = alias

	return alias
}

func (aliases *reportAddressAliases) redactString(text string) string {
	return string(aliases.redactBytes([]byte(text)))
}

func (aliases *reportAddressAliases) redactBytes(text []byte) []byte {
	if len(text) == 0 {
		return text
	}
	redacted := make([]byte, 0, len(text))
	for position := 0; position < len(text); {
		if !addressLiteralByte(text[position]) {
			redacted = append(redacted, text[position])
			position++

			continue
		}
		end := position
		for end < len(text) && addressLiteralByte(text[end]) {
			end++
		}
		redacted = aliases.appendRedactedRun(redacted, text[position:end])
		position = end
	}

	return redacted
}

func withALeadingAddressFragmentReplaced(text []byte) []byte {
	leadingRunLength := 0
	for leadingRunLength < len(text) && addressLiteralByte(text[leadingRunLength]) {
		leadingRunLength++
	}
	leadingRun := text[:leadingRunLength]
	if !runCanHoldAnAddress(leadingRun) || runIsADate(leadingRun) {
		return slices.Clone(text)
	}
	if end, _ := newReportAddressAliases().longestAddressLiteralAt(leadingRun, 0); end > 0 {
		return slices.Clone(text)
	}

	return append([]byte(addressFragmentPlaceholder), text[leadingRunLength:]...)
}

func runIsADate(run []byte) bool {
	_, err := time.Parse(time.DateOnly, string(run))

	return err == nil
}

func hexDigit(character byte) bool {
	return character >= '0' && character <= '9' || character >= 'a' && character <= 'f' || character >= 'A' && character <= 'F'
}

func decimalDigit(character byte) bool {
	return character >= '0' && character <= '9'
}

func addressSeparator(character byte) bool {
	return character == ':' || character == '.' || character == '-'
}

func addressLiteralByte(character byte) bool {
	return hexDigit(character) || addressSeparator(character)
}

func runCanHoldAnAddress(run []byte) bool {
	separators, hexDigits := 0, 0
	for _, character := range run {
		if addressSeparator(character) {
			separators++

			continue
		}
		hexDigits++
	}

	return separators >= fewestSeparatorsInAnAddress && hexDigits > 0
}

func (aliases *reportAddressAliases) appendRedactedRun(redacted, run []byte) []byte {
	if !runCanHoldAnAddress(run) {
		return append(redacted, run...)
	}
	copied := 0
	for start := 0; start < len(run); start++ {
		if start > 0 && !addressSeparator(run[start-1]) {
			continue
		}
		end, replacement := aliases.longestAddressLiteralAt(run, start)
		if end == start {
			continue
		}
		redacted = append(redacted, run[copied:start]...)
		redacted = append(redacted, replacement...)
		copied = end
		start = end - 1
	}

	return append(redacted, run[copied:]...)
}

func (aliases *reportAddressAliases) longestAddressLiteralAt(run []byte, start int) (int, string) {
	for end := min(len(run), start+longestAddressLiteral); end > start; end-- {
		if end < len(run) && !addressSeparator(run[end]) {
			continue
		}
		if replacement, recognized := aliases.replacementForLiteral(run, start, end); recognized {
			return end, replacement
		}
	}

	return start, ""
}

func (aliases *reportAddressAliases) replacementForLiteral(run []byte, start, end int) (string, bool) {
	first, last := run[start], run[end-1]
	if first == '.' || first == '-' || last == '.' || last == '-' {
		return "", false
	}
	literal := string(run[start:end])
	firstSeparator := strings.IndexAny(literal, ":-.")
	if firstSeparator < 0 {
		return "", false
	}
	if hardwareAddress, err := net.ParseMAC(literal); err == nil {
		if literalContinuesAfter(run, end, literal[firstSeparator]) {
			return "", false
		}

		return aliases.aliasFor(addressClassMAC, hardwareAddress.String()), true
	}
	if address, recognized := dottedQuadAddress(literal); recognized {
		if dottedQuadContinues(run, start, end) {
			return "", false
		}

		return aliases.replacementForIPv4(literal, address), true
	}

	return aliases.replacementForIPv6(run, end, literal)
}

func (aliases *reportAddressAliases) replacementForIPv6(run []byte, end int, literal string) (string, bool) {
	address, err := netip.ParseAddr(literal)
	if err != nil || !address.Is6() || literalContinuesAfter(run, end, ':') {
		return "", false
	}
	if address.IsUnspecified() || address.IsLoopback() {
		return literal, true
	}

	return aliases.aliasFor(addressClassIPv6, address.String()), true
}

func literalContinuesAfter(run []byte, end int, separator byte) bool {
	return end+1 < len(run) && run[end] == separator && hexDigit(run[end+1])
}

func dottedQuadAddress(literal string) (netip.Addr, bool) {
	parts := strings.Split(literal, ".")
	if len(parts) != ipv4OctetCount {
		return netip.Addr{}, false
	}
	var octets [ipv4OctetCount]byte
	for index, part := range parts {
		if part == "" || len(part) > ipv4OctetDigitLimit {
			return netip.Addr{}, false
		}
		value := 0
		for _, digit := range []byte(part) {
			if !decimalDigit(digit) {
				return netip.Addr{}, false
			}
			value = value*decimalBase + int(digit-'0')
		}
		if value > ipv4OctetMaximum {
			return netip.Addr{}, false
		}
		octets[index] = byte(value)
	}

	return netip.AddrFrom4(octets), true
}

func dottedQuadContinues(run []byte, start, end int) bool {
	continuesBefore := start >= 2 && run[start-1] == '.' && decimalDigit(run[start-2])
	continuesAfter := end+1 < len(run) && run[end] == '.' && decimalDigit(run[end+1])

	return continuesBefore || continuesAfter
}

func (aliases *reportAddressAliases) replacementForIPv4(literal string, address netip.Addr) string {
	switch firstOctet := address.As4()[0]; {
	case firstOctet == ipv4ThisNetworkFirstOctet, firstOctet == ipv4LoopbackFirstOctet, firstOctet == ipv4NetmaskFirstOctet:
		return literal
	case address.IsPrivate():
		return aliases.aliasFor(addressClassPrivateIPv4, address.String())
	case carrierNATPrefix.Contains(address):
		return aliases.aliasFor(addressClassCarrierNATIPv4, address.String())
	case address.IsLinkLocalUnicast():
		return aliases.aliasFor(addressClassLinkLocalIPv4, address.String())
	case address.IsMulticast():
		return aliases.aliasFor(addressClassMulticastIPv4, address.String())
	default:
		return aliases.aliasFor(addressClassPublicIPv4, address.String())
	}
}

func redactEventAddresses(event *sentry.Event) {
	aliases := newReportAddressAliases()
	event.Message = aliases.redactString(event.Message)
	for index := range event.Exception {
		event.Exception[index].Value = aliases.redactString(event.Exception[index].Value)
	}
	breadcrumbs := make([]*sentry.Breadcrumb, 0, len(event.Breadcrumbs))
	for _, breadcrumb := range event.Breadcrumbs {
		redacted := *breadcrumb
		redacted.Message = aliases.redactString(breadcrumb.Message)
		redacted.Data = aliases.redactStringValues(breadcrumb.Data)
		breadcrumbs = append(breadcrumbs, &redacted)
	}
	event.Breadcrumbs = breadcrumbs
	for _, span := range event.Spans {
		span.Description = aliases.redactString(span.Description)
		span.Data = aliases.redactStringValues(span.Data)
	}
	attachments := make([]*sentry.Attachment, 0, len(event.Attachments))
	for _, attachment := range event.Attachments {
		attachments = append(attachments, compressLargeDiagnostics(&sentry.Attachment{
			Filename: attachment.Filename, ContentType: attachment.ContentType, Payload: aliases.redactBytes(attachment.Payload),
		}))
	}
	event.Attachments = attachments
}

func (aliases *reportAddressAliases) redactStringValues(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	redacted := make(map[string]any, len(values))
	for _, key := range slices.Sorted(maps.Keys(values)) {
		value := values[key]
		if text, isText := value.(string); isText {
			redacted[key] = aliases.redactString(text)

			continue
		}
		redacted[key] = value
	}

	return redacted
}

func (aliases *reportAddressAliases) redactStringAttributes(attributes map[string]attribute.Value) map[string]attribute.Value {
	redacted := make(map[string]attribute.Value, len(attributes))
	for _, key := range slices.Sorted(maps.Keys(attributes)) {
		redacted[key] = aliases.redactStringAttribute(attributes[key])
	}

	return redacted
}

func (aliases *reportAddressAliases) redactStringAttribute(value attribute.Value) attribute.Value {
	if value.Type() == attribute.STRING {
		return attribute.StringValue(aliases.redactString(value.AsString()))
	}
	if value.Type() != attribute.STRINGSLICE {
		return value
	}
	texts := make([]string, 0, len(value.AsStringSlice()))
	for _, text := range value.AsStringSlice() {
		texts = append(texts, aliases.redactString(text))
	}

	return attribute.StringSliceValue(texts)
}

func redactMetricAttributesExceptCatalogNATDestinations(metric *sentry.Metric, selectedProfileID string) map[string]attribute.Value {
	redacted := newReportAddressAliases().redactStringAttributes(metric.Attributes)
	if metric.Name != MetricNATDestinationPackets {
		return redacted
	}
	destination, present := metric.Attributes[MetricAttributeNATDestination]
	if present && natDestinationListedByTheCatalogProfile(selectedProfileID, destination.AsString()) {
		redacted[MetricAttributeNATDestination] = destination
	}

	return redacted
}

func natDestinationListedByTheCatalogProfile(profileID, destination string) bool {
	profile, found := config.DefaultCatalog().Profile(profileID)
	if !found {
		return false
	}
	reported, err := netip.ParsePrefix(destination)
	if err != nil {
		return false
	}

	return slices.ContainsFunc(profile.Config.WAN.NATDestinations, func(listed string) bool {
		catalogPrefix, _ := netip.ParsePrefix(listed)

		return catalogPrefix.Masked() == reported.Masked()
	})
}

func compressLargeDiagnostics(attachment *sentry.Attachment) *sentry.Attachment {
	if attachment.Filename != attachmentName || len(attachment.Payload) <= attachmentCompressionThreshold {
		return attachment
	}
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, _ = writer.Write(attachment.Payload)
	_ = writer.Close()

	return &sentry.Attachment{Filename: attachment.Filename + ".gz", ContentType: "application/gzip", Payload: compressed.Bytes()}
}
