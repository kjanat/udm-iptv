package telemetry

import (
	"bytes"
	"context"
	"io"
	"os"
	"slices"
	"sync"
	"unicode"

	"github.com/getsentry/sentry-go"

	"github.com/kjanat/udm-iptv/internal/config"
)

const (
	// Keep recent evidence without streaming normal subprocess output to Sentry.
	outputTailLimit = 64 << 10
	outputSources   = 8
)

// LineWriter retains the most recent output for an error attachment. The caller
// still writes the complete stream to its normal local output independently.
func (r *Reporter) LineWriter(_ context.Context, source string) io.Writer {
	if r == nil || r.client == nil || !r.settings.Logs || !r.settings.Errors {
		return io.Discard
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.outputTails == nil {
		r.outputTails = make(map[string]*outputTail)
	}
	if existing := r.outputTails[source]; existing != nil {
		return existing
	}
	if len(r.outputTails) >= outputSources {
		return io.Discard
	}
	writer := &outputTail{owner: r}
	r.outputTails[source] = writer
	return writer
}

type outputTail struct {
	owner                          *Reporter
	mu                             sync.Mutex
	buffer                         []byte
	bufferStartsMidwayThroughALine bool
	outputWasDiscarded             bool
}

func (tail *outputTail) Write(data []byte) (int, error) {
	tail.mu.Lock()
	defer tail.mu.Unlock()
	streamed := len(tail.buffer) + len(data)
	retained := 0
	if tail.owner.logsEnabled() {
		retained = min(streamed, outputTailLimit)
	}
	discarded := streamed - retained
	if discarded > 0 {
		tail.outputWasDiscarded = true
		tail.bufferStartsMidwayThroughALine = byteOfTheBufferFollowedByData(tail.buffer, data, discarded-1) != '\n'
	}
	switch {
	case discarded >= len(tail.buffer):
		tail.buffer = append(tail.buffer[:0], data[discarded-len(tail.buffer):]...)
	case discarded > 0:
		kept := copy(tail.buffer, tail.buffer[discarded:])
		tail.buffer = append(tail.buffer[:kept], data...)
	default:
		tail.buffer = append(tail.buffer, data...)
	}
	return len(data), nil
}

func byteOfTheBufferFollowedByData(buffer, data []byte, index int) byte {
	if index < len(buffer) {
		return buffer[index]
	}
	return data[index-len(buffer)]
}

func (tail *outputTail) bytes() []byte {
	tail.mu.Lock()
	defer tail.mu.Unlock()
	kept := tail.buffer
	if tail.bufferStartsMidwayThroughALine {
		kept = withoutThePartialLineAtTheStartOfACutTail(kept)
	}
	if tail.outputWasDiscarded {
		return withALeadingAddressFragmentReplaced(kept)
	}
	return slices.Clone(kept)
}

func withoutThePartialLineAtTheStartOfACutTail(text []byte) []byte {
	if _, afterTheFirstNewline, found := bytes.Cut(text, []byte{'\n'}); found {
		return afterTheFirstNewline
	}
	if tokenBoundary := bytes.IndexFunc(text, unicode.IsSpace); tokenBoundary >= 0 {
		return text[tokenBoundary:]
	}
	return text[len(text):]
}

func (r *Reporter) logsEnabled() bool {
	if !r.settings.Logs {
		return false
	}
	if r.configPath == "" {
		return true
	}
	return !r.savedLogsOptOut.optedOutAfterParsingTheConfigurationFileWhenItChanged(r.configPath)
}

type logsOptOutParsedFromTheSavedConfiguration struct {
	mu                                       sync.Mutex
	configurationFileWhenLastParsed          os.FileInfo
	logsOptedOutInTheLastParsedConfiguration bool
}

func (optOut *logsOptOutParsedFromTheSavedConfiguration) optedOutAfterParsingTheConfigurationFileWhenItChanged(path string) bool {
	optOut.mu.Lock()
	defer optOut.mu.Unlock()
	observed, err := os.Stat(path)
	if err != nil || configurationFileUnchangedSinceItWasLastParsed(optOut.configurationFileWhenLastParsed, observed) {
		return optOut.logsOptedOutInTheLastParsedConfiguration
	}
	optOut.configurationFileWhenLastParsed = observed
	if value, err := config.Load(path); err == nil {
		optOut.logsOptedOutInTheLastParsedConfiguration = !value.Telemetry.RemoteReportingConsented() || !value.Telemetry.Logs
	}
	return optOut.logsOptedOutInTheLastParsedConfiguration
}

func configurationFileUnchangedSinceItWasLastParsed(parsed, observed os.FileInfo) bool {
	return parsed != nil && os.SameFile(parsed, observed) && parsed.Size() == observed.Size() && parsed.ModTime().Equal(observed.ModTime())
}

func (r *Reporter) outputAttachments() []*sentry.Attachment {
	if !r.logsEnabled() {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var attachments []*sentry.Attachment
	for source, tail := range r.outputTails {
		if data := tail.bytes(); len(data) != 0 {
			attachments = append(attachments, &sentry.Attachment{
				Filename: "udm-iptv-" + source + "-tail.log", ContentType: "application/octet-stream", Payload: data,
			})
		}
	}
	return attachments
}
