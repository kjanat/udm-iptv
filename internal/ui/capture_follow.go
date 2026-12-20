package ui

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/kjanat/udm-iptv/internal/diagnostics"
)

type captureFileFollower struct {
	followedFile          os.FileInfo
	consumedByteCount     int64
	unterminatedLastLine  []byte
	textCaptureContent    []byte
	timeline              incrementalTimeline
	structuredEventCount  int
	firstEventPrivacy     string
	lastEventAddressOrder []string
	latestSnapshot        *diagnostics.Snapshot

	completedEventSeen    bool
	stoppedEventSeen      bool
	partialFinalEventSeen bool

	completedTextSeen    bool
	stoppedTextSeen      bool
	partialFinalTextSeen bool

	expectedCompletionSeen bool
	expectedCompletion     time.Time
}

func (follower *captureFileFollower) readAppendedBytes(path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("open capture: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return false, fmt.Errorf("stat capture: %w", err)
	}
	reloaded := false
	if follower.followedFile != nil && (!os.SameFile(follower.followedFile, info) || info.Size() < follower.consumedByteCount) {
		*follower = captureFileFollower{}
		reloaded = true
	}
	follower.followedFile = info
	appended := make([]byte, info.Size()-follower.consumedByteCount)
	if _, err := io.ReadFull(io.NewSectionReader(file, follower.consumedByteCount, int64(len(appended))), appended); err != nil {
		return reloaded, fmt.Errorf("read appended capture bytes: %w", err)
	}
	follower.consumedByteCount += int64(len(appended))
	follower.consumeAppendedBytes(appended)

	return reloaded || len(appended) > 0, nil
}

func (follower *captureFileFollower) consumeAppendedBytes(appended []byte) {
	follower.unterminatedLastLine = append(follower.unterminatedLastLine, appended...)
	lastNewline := bytes.LastIndexByte(follower.unterminatedLastLine, '\n')
	if lastNewline < 0 {
		return
	}
	completeLines := follower.unterminatedLastLine[:lastNewline+1]
	follower.unterminatedLastLine = bytes.Clone(follower.unterminatedLastLine[lastNewline+1:])
	follower.consumeCompleteLines(completeLines)
}

func (follower *captureFileFollower) consumeCompleteLines(completeLines []byte) {
	content := string(completeLines)
	if !follower.expectedCompletionSeen && strings.Contains(content, expectedCompletionMarker) {
		follower.expectedCompletionSeen = true
		follower.expectedCompletion = captureCompletion(content)
	}
	follower.completedTextSeen = follower.completedTextSeen || captureCompleted(content)
	follower.stoppedTextSeen = follower.stoppedTextSeen || captureStopped(content)
	follower.partialFinalTextSeen = follower.partialFinalTextSeen || strings.Contains(content, diagnostics.PartialFinalSnapshotHeading)
	for line := range strings.SplitSeq(content, "\n") {
		if event, ok := parseCaptureLine(line); ok {
			follower.consumeEvent(&event)
		}
	}
	if follower.structuredEventCount == 0 {
		follower.textCaptureContent = append(follower.textCaptureContent, completeLines...)
	} else {
		follower.textCaptureContent = nil
	}
}

func (follower *captureFileFollower) consumeEvent(event *diagnostics.Event) {
	if follower.structuredEventCount == 0 {
		follower.firstEventPrivacy = event.Privacy
	}
	follower.structuredEventCount++
	follower.lastEventAddressOrder = event.AddressOrder
	if event.Snapshot != nil {
		follower.latestSnapshot = event.Snapshot
	}
	switch event.Type {
	case diagnostics.EventCompleted:
		follower.completedEventSeen = true
	case diagnostics.EventFailed, diagnostics.EventTimeout:
		follower.stoppedEventSeen = true
	case diagnostics.EventPartialFinal:
		follower.partialFinalEventSeen = true
	}
	follower.timeline.appendEvent(event)
}

func (follower *captureFileFollower) structured() bool {
	return follower.structuredEventCount > 0
}

func (follower *captureFileFollower) textContent() string {
	return string(follower.textCaptureContent) + string(follower.unterminatedLastLine)
}

func (follower *captureFileFollower) textCaptureCompleted() bool {
	return follower.completedTextSeen || captureCompleted(string(follower.unterminatedLastLine))
}

func (follower *captureFileFollower) textCaptureStopped() bool {
	return follower.stoppedTextSeen || captureStopped(string(follower.unterminatedLastLine))
}

func (follower *captureFileFollower) textCaptureFinalSnapshotPartial() bool {
	return follower.partialFinalTextSeen || strings.Contains(string(follower.unterminatedLastLine), diagnostics.PartialFinalSnapshotHeading)
}

func (follower *captureFileFollower) privacy() []string {
	if follower.firstEventPrivacy != diagnostics.PrivacySanitized {
		return []string{"Privacy: " + diagnostics.PrivacyPrivate}
	}
	lines := []string{"Privacy: " + diagnostics.PrivacySanitized}
	if len(follower.lastEventAddressOrder) > 0 {
		lines = append(lines, "Original IPv4 order: "+strings.Join(follower.lastEventAddressOrder, " < "))
	}

	return lines
}
