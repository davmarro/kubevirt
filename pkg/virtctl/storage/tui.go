/*
 * This file is part of the KubeVirt project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * Copyright The KubeVirt Authors.
 */

package storage

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/mattn/go-runewidth"
	"github.com/spf13/cobra"
	"golang.org/x/term"
	"k8s.io/apimachinery/pkg/types"
)

const (
	screenRefresh = 5 * time.Second
	enterScreen   = "\x1b[?1049h\x1b[?25l"
	leaveScreen   = "\x1b[0m\x1b[?25h\x1b[?1049l"
	clearScreen   = "\x1b[H\x1b[J"
	boldText      = "\x1b[1m"
	vmColor       = "\x1b[36m"
	hostColor     = "\x1b[35m"
	resetStyle    = "\x1b[0m"

	storageSection = "── Storage ────────────────────────────────────────────────────────────"
	ioSection      = "── I/O performance ────────────────────────────────────────────────────"
	signalsSection = "── I/O signals ────────────────────────────────────────────────────────"

	panStep = 8
)

type diskKey byte

const (
	keyDetails diskKey = 'd'
	keyHost    diskKey = 'h'
	keyQuit    diskKey = 'q'
	keyOpen    diskKey = '\r'
	keyBack    diskKey = 0x7f
	keyUp      diskKey = 'A'
	keyDown    diskKey = 'B'
	keyRight   diskKey = 'C'
	keyLeft    diskKey = 'D'
)

type storageLocation struct {
	vm, disk string
}

type diskViewport struct {
	location     storageLocation
	selected     string
	details      bool
	line, column int
}

type hostDeviceScope struct {
	node   string
	vmiUID types.UID
	pvcUID types.UID
}

type hostDeviceMapping struct {
	scope  hostDeviceScope
	device string
}

func (r vmStorageReport) hostScope() hostDeviceScope {
	if !vmiRunningOnNode(r.vmi) {
		return hostDeviceScope{}
	}
	return hostDeviceScope{node: r.node, vmiUID: r.vmi.UID, pvcUID: r.disks[0].pvcUID}
}

func (m hostDeviceMapping) deviceFor(scope hostDeviceScope) string {
	if scope.node != "" && m.scope == scope {
		return m.device
	}
	return ""
}

type hostDevicePicker struct {
	view  diskViewport
	frame diskFrame
}

type diskSnapshot struct {
	device   string
	storage  vmStorageReport
	metrics  diskMetrics
	source   *prometheusSource
	warnings string
}

type diskFrame struct {
	snapshot *diskSnapshot
	choices  []string
	header   []string
	lines    []string
	help     string
	details  bool
	err      error
}

func storageTerminal(cmd *cobra.Command) (input, output *os.File, interactive bool) {
	input, _ = cmd.InOrStdin().(*os.File)
	output, _ = cmd.OutOrStdout().(*os.File)
	return input, output, terminalInputSupported && os.Getenv("TERM") != "dumb" &&
		input != nil && term.IsTerminal(int(input.Fd())) &&
		output != nil && term.IsTerminal(int(output.Fd()))
}

func (s *storageCommand) runStorageTUI(parent context.Context, initial storageLocation, input, output *os.File) (err error) {
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	fd := int(input.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return fmt.Errorf("cannot set terminal to raw mode: %w", err)
	}
	defer func() {
		_, screenErr := io.WriteString(output, leaveScreen)
		err = errors.Join(err, term.Restore(fd, state), screenErr)
	}()
	if _, err := io.WriteString(output, enterScreen); err != nil {
		return err
	}

	keys := make(chan diskKey)
	inputDone := make(chan struct{})
	go func() {
		defer close(inputDone)
		defer close(keys)
		reader := bufio.NewReader(terminalInput{ctx, fd})
		for {
			key, err := readDiskKey(reader)
			if err != nil {
				return
			}
			select {
			case keys <- key:
			case <-ctx.Done():
				return
			}
			if key == keyQuit {
				return
			}
		}
	}()
	defer func() {
		stop()
		<-inputDone
	}()
	resizes := make(chan os.Signal, 1)
	signal.Notify(resizes, terminalResizeSignal)
	defer signal.Stop(resizes)

	source := newPrometheusSource(s.prometheusURL, s.prometheusCA, s.client.Config)
	var frame diskFrame
	var picker *hostDevicePicker
	mappings := map[storageLocation]hostDeviceMapping{}
	var pending <-chan diskFrame
	var cancelRequest context.CancelFunc
	defer func() {
		if cancelRequest != nil {
			cancelRequest()
		}
	}()
	view := diskViewport{location: initial, details: s.details}
	request := func(snapshot *diskSnapshot) {
		if cancelRequest != nil {
			cancelRequest()
		}
		requestContext, cancel := context.WithTimeout(ctx, monitoringTimeout)
		cancelRequest = cancel
		result := make(chan diskFrame, 1)
		pending = result
		if picker != nil {
			menu, node := picker.frame, frame.snapshot.storage.node
			go func() { result <- loadHostDeviceMenu(requestContext, source, node, menu) }()
			return
		}
		location, details := view.location, view.details
		mapping := mappings[location]
		go func() {
			result <- s.loadStorageFrame(requestContext, initial.vm, location, source, details, snapshot, mapping)
		}()
	}
	request(nil)
	ticker := time.NewTicker(screenRefresh)
	defer ticker.Stop()
	_, noColor := os.LookupEnv("NO_COLOR")
	status := "Loading view…"
	var opened bool
	for {
		width, height, err := term.GetSize(int(output.Fd()))
		if err != nil {
			return err
		}
		currentView, currentFrame := &view, frame
		if picker != nil {
			currentView, currentFrame = &picker.view, picker.frame
		}
		if err := currentView.draw(output, currentFrame, status, width, height, !noColor); err != nil {
			return err
		}

		select {
		case <-ctx.Done():
			return nil
		case <-resizes:
		case <-ticker.C:
			if pending == nil && picker == nil {
				request(nil)
			}
		case key, ok := <-keys:
			if !ok || key == keyQuit {
				return nil
			}
			if picker != nil {
				switch key {
				case keyBack:
					cancelRequest()
					pending, picker, status = nil, nil, ""
				case keyOpen:
					if device := picker.selectedDevice(); device != "" {
						mappings[view.location] = hostDeviceMapping{scope: frame.snapshot.storage.hostScope(), device: device}
						picker = nil
						status = "Loading Host metrics…"
						request(nil)
					}
				default:
					picker.view.navigate(key, picker.frame.choices)
				}
				continue
			}
			if key == keyHost && view.location.disk != "" {
				switch {
				case s.prometheusURL == "":
					status = fmt.Sprintf("Set --%s to list Host devices.", prometheusURLFlag)
				case frame.snapshot == nil || !vmiRunningOnNode(frame.snapshot.storage.vmi):
					status = "A running VM is required to list Host devices."
				default:
					picker = newHostDevicePicker(frame)
					status = ""
					request(nil)
				}
				continue
			}
			if view.navigate(key, frame.choices) {
				frame = diskFrame{}
				status = "Loading view…"
				request(nil)
			} else if key == keyDetails && view.location.disk != "" && pending == nil {
				status = "Loading view…"
				request(frame.snapshot)
			}
		case next := <-pending:
			cancelRequest()
			pending = nil
			if picker != nil {
				if next.err != nil {
					status = "Cannot list Host devices · " + next.err.Error()
					next.lines = []string{"Host device list unavailable."}
				}
				picker.frame = next
				continue
			}
			switch {
			case next.err != nil:
				if !opened && initial == view.location {
					return next.err
				}
				status = "Load failed · " + next.err.Error()
				if len(frame.header) > 0 {
					status = "Refresh failed · showing last successful report · " + next.err.Error()
				}
			case next.details != view.details && view.location.disk != "":
				status = "Loading view…"
				request(next.snapshot)
			default:
				frame = next
				status = ""
				opened = true
			}
		}
	}
}

func newHostDevicePicker(frame diskFrame) *hostDevicePicker {
	header := slices.Clone(frame.header[:2])
	header = append(header, "Select a Host device  ·  Metrics cover the whole device")
	if path := frame.snapshot.storage.disks[0].hostPath; path != "" {
		header = append(header, "PV PATH  "+reportLines(path)[0])
	}
	return &hostDevicePicker{
		view: diskViewport{selected: frame.snapshot.device},
		frame: diskFrame{header: header, choices: []string{},
			lines: []string{"Loading Host devices…"},
			help:  "↑↓ Select   Enter Map   Backspace Cancel   q Quit"},
	}
}

func loadHostDeviceMenu(ctx context.Context, source *prometheusSource, node string, frame diskFrame) diskFrame {
	devices, err := (hostLevel{source: source}).availableDevices(ctx, node, time.Now())
	frame.err = err
	if len(devices) == 0 {
		frame.lines = []string{"No recent node-exporter devices found on this node."}
		return frame
	}
	frame.choices = devices
	frame.lines = make([]string, len(devices))
	for i, device := range devices {
		frame.lines[i] = reportLines(device)[0]
	}
	return frame
}

func (p *hostDevicePicker) selectedDevice() string {
	if len(p.frame.choices) == 0 {
		return ""
	}
	return p.frame.choices[p.view.selectedIndex(p.frame.choices)]
}

func (s *storageCommand) loadStorageFrame(ctx context.Context, initialVM string, location storageLocation, source *prometheusSource, details bool, snapshot *diskSnapshot, mapping hostDeviceMapping) diskFrame {
	command := *s
	command.disk = location.disk
	if location.vm != initialVM {
		command.hostDevices = nil
	} else if location.disk != "" {
		device, mapped := s.hostDevices[location.disk]
		command.hostDevices = nil
		if mapped {
			command.hostDevices = map[string]string{location.disk: device}
		}
	}
	if location.disk != "" {
		return command.loadDiskFrame(ctx, location.vm, source, details, snapshot, mapping)
	}
	return command.loadMenuFrame(ctx, location.vm)
}

func (s *storageCommand) loadMenuFrame(ctx context.Context, vm string) diskFrame {
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	var output, warnings bytes.Buffer
	cmd.SetErr(&warnings)
	w := tabwriter.NewWriter(&output, 0, 4, 2, ' ', 0)
	var choices []string
	header := reportLines("Namespace  " + s.namespace)
	if vm == "" {
		items, err := s.readVMs(ctx)
		if err != nil {
			return diskFrame{err: err}
		}
		choices = make([]string, len(items))
		for i, item := range items {
			choices[i] = item.Name
		}
		if len(items) == 0 {
			fmt.Fprintln(w, "No virtual machines found.")
		} else {
			printVMRows(w, items)
		}
	} else {
		report, err := s.readVMStorage(cmd, vm)
		if err != nil {
			return diskFrame{err: err}
		}
		header = reportLines(fmt.Sprintf("VM       %s/%s (%s)\nNODE     %s", s.namespace, vm, report.phase, report.node))
		choices = make([]string, len(report.disks))
		for i, disk := range report.disks {
			choices[i] = disk.name
		}
		printVMDisks(w, report.disks, false)
	}
	if err := w.Flush(); err != nil {
		return diskFrame{err: err}
	}
	lines := reportLines(output.String())
	if len(choices) > 0 {
		header, lines = append(header, "  "+lines[0]), lines[1:]
	}
	if warnings.Len() > 0 {
		lines = append(lines, reportLines("\n"+warnings.String())...)
	}
	return diskFrame{header: header, lines: lines, choices: choices}
}

func (s storageCommand) loadDiskFrame(ctx context.Context, vm string, source *prometheusSource, details bool, snapshot *diskSnapshot, mapping hostDeviceMapping) diskFrame {
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	var output, warnings bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&warnings)
	if snapshot == nil {
		report, err := s.readVMStorage(cmd, vm)
		if err != nil {
			return diskFrame{err: err}
		}
		var monitoring *prometheusSource
		if s.prometheusURL != "" {
			monitoring = source
		}
		if mapping.device != "" {
			s.hostDevices = nil
			if device := mapping.deviceFor(report.hostScope()); device != "" {
				s.hostDevices = map[string]string{s.disk: device}
			} else {
				cmd.PrintErrln("Warning: select the Host device again after the VM, node or volume changed.")
			}
		}
		domain := domainLevel{source: monitoring, disk: s.disk}
		host := hostLevel{source: monitoring, devices: s.hostDevices}
		metrics, err := readDiskMetrics(cmd, report.vmi, report.disks[0], domain, host)
		if err != nil {
			return diskFrame{err: err}
		}
		snapshot = &diskSnapshot{device: s.hostDevices[s.disk], storage: report, metrics: metrics, source: source, warnings: warnings.String()}
		warnings.Reset()
	} else {
		s.hostDevices = nil
		if snapshot.device != "" {
			s.hostDevices = map[string]string{s.disk: snapshot.device}
		}
	}

	var err error
	if details {
		s.details = true
		err = s.printVMStorage(cmd, snapshot.storage, snapshot)
	} else {
		err = s.printScreenSummary(cmd, snapshot)
	}
	if err != nil {
		return diskFrame{err: err}
	}
	body := output.String()
	if messages := snapshot.warnings + warnings.String(); messages != "" {
		body += "\n" + messages
	}
	return diskFrame{
		snapshot: snapshot,
		header:   s.diskScreenHeader(snapshot),
		lines:    reportLines(body),
		details:  details,
	}
}

func (s *storageCommand) diskScreenHeader(snapshot *diskSnapshot) []string {
	report, metrics := snapshot.storage, snapshot.metrics
	lines := []string{
		fmt.Sprintf("VM       %s/%s (%s)", s.namespace, report.name, report.phase),
		fmt.Sprintf("NODE     %s    DISK %s", report.node, s.disk),
	}
	if s.prometheusURL != "" && vmiRunningOnNode(report.vmi) {
		lines = append(lines, fmt.Sprintf("WINDOW   Last %s · evaluated at %s",
			metrics.window, metrics.at.UTC().Format("15:04:05 UTC")))
		rates := metrics.domain.rates[s.disk]
		read, hasRead := rates[IOPSRead]
		write, hasWrite := rates[IOPSWrite]
		flush, hasFlush := rates[FlushRequests]
		switch {
		case len(rates) == 0:
			lines = append(lines, "I/O      VM disk metrics unavailable")
		case hasRead && hasWrite && hasFlush && read == 0 && write == 0 && flush == 0 && len(metrics.domain.distributions) == 0:
			lines = append(lines, "I/O      No completed VM disk I/O in this window")
		}
	}
	return reportLines(strings.Join(lines, "\n"))
}

func (s *storageCommand) printScreenSummary(cmd *cobra.Command, snapshot *diskSnapshot) error {
	report, metrics := snapshot.storage, snapshot.metrics
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, storageSection)
	printVMDisks(w, report.disks, false)
	if err := w.Flush(); err != nil {
		return err
	}
	if err := report.csi.printVolumeWarnings(cmd, report.disks, nil, true); err != nil {
		return err
	}
	fmt.Fprintln(w, "\n"+ioSection)
	switch {
	case !vmiRunningOnNode(report.vmi):
		fmt.Fprintln(w, "I/O performance unavailable (VMI is not running on a node).")
	case s.prometheusURL == "":
		fmt.Fprintf(w, "I/O performance unavailable (set --%s).\n", prometheusURLFlag)
	default:
		device := s.hostDevices[s.disk]
		printDiskSummary(w, s.disk, device, metrics.domain, metrics.host[device], true)
	}
	return w.Flush()
}

func (s *storageCommand) printScreenDetails(cmd *cobra.Command, report vmStorageReport, host hostLevel, metrics diskMetrics) error {
	if s.prometheusURL == "" || !vmiRunningOnNode(report.vmi) {
		if err := host.print(cmd, report.vmi, report.disks); err != nil {
			return err
		}
		if err := (domainLevel{source: host.source, disk: s.disk}).print(cmd, report.vmi, report.disks); err != nil {
			return err
		}
	} else {
		if len(host.devices) > 0 {
			if err := host.writePerformance(cmd.OutOrStdout(), report.vmi, report.disks, metrics.host, metrics.at, metrics.window); err != nil {
				return err
			}
		}
		if err := writeDomainPerformance(cmd.OutOrStdout(), report.disks, metrics.domain, metrics.at, metrics.window); err != nil {
			return err
		}
	}
	return guestLevel{source: host.source, client: s.client}.print(cmd, report.vmi, s.disk)
}

func readDiskKey(reader *bufio.Reader) (diskKey, error) {
	for {
		key, err := reader.ReadByte()
		if err != nil {
			return 0, err
		}
		switch key {
		case byte(keyDetails), byte(keyHost):
			return diskKey(key), nil
		case '\r', '\n':
			return keyOpen, nil
		case 0x08, byte(keyBack):
			return keyBack, nil
		case byte(keyQuit), 0x03:
			return keyQuit, nil
		case 0x1b:
			prefix, err := reader.ReadByte()
			if err != nil {
				return 0, err
			}
			if prefix != '[' && prefix != 'O' {
				if err := reader.UnreadByte(); err != nil {
					return 0, err
				}
				continue
			}
			for {
				code, err := reader.ReadByte()
				if err != nil {
					return 0, err
				}
				switch diskKey(code) {
				case keyUp, keyDown, keyRight, keyLeft:
					return diskKey(code), nil
				}
				if code >= 0x40 && code <= 0x7e {
					break
				}
			}
		}
	}
}

// navigate returns true when a key opens a different VM or disk.
func (v *diskViewport) navigate(key diskKey, choices []string) bool {
	switch key {
	case keyOpen:
		if v.location.disk != "" || len(choices) == 0 {
			return false
		}
		name := choices[v.selectedIndex(choices)]
		if v.location.vm == "" {
			*v = diskViewport{location: storageLocation{vm: name}}
		} else {
			*v = diskViewport{location: storageLocation{vm: v.location.vm, disk: name}}
		}
		return true
	case keyBack:
		if v.location.disk != "" {
			*v = diskViewport{location: storageLocation{vm: v.location.vm}, selected: v.location.disk}
		} else if v.location.vm != "" {
			*v = diskViewport{selected: v.location.vm}
		} else {
			return false
		}
		return true
	}

	if v.location.disk != "" || key == keyLeft || key == keyRight {
		v.move(key)
	} else if len(choices) > 0 {
		index := v.selectedIndex(choices)
		switch key {
		case keyUp:
			v.selected = choices[max(0, index-1)]
		case keyDown:
			v.selected = choices[min(len(choices)-1, index+1)]
		}
	}
	return false
}

func (v *diskViewport) selectedIndex(choices []string) int {
	return max(0, slices.Index(choices, v.selected))
}

func (v *diskViewport) move(key diskKey) {
	switch key {
	case keyDetails:
		v.details = !v.details
		v.line, v.column = 0, 0
	case keyUp:
		v.line = max(0, v.line-1)
	case keyDown:
		v.line++
	case keyLeft:
		v.column = max(0, v.column-panStep)
	case keyRight:
		v.column += panStep
	}
}

func (v *diskViewport) draw(output io.Writer, frame diskFrame, status string, width, height int, color bool) error {
	if width < 1 || height < 1 {
		return nil
	}
	var screen strings.Builder
	screen.WriteString(clearScreen)
	header := frame.header[:min(len(frame.header), max(0, height-2))]
	bodyHeight := max(0, height-len(header)-2)
	selected, columns := -1, width
	if len(frame.choices) > 0 {
		selected = v.selectedIndex(frame.choices)
		v.selected = frame.choices[selected]
		if bodyHeight > 0 {
			v.line = min(selected, max(v.line, selected-bodyHeight+1))
		}
		columns = max(0, width-2)
	}
	v.line = min(v.line, max(0, len(frame.lines)-bodyHeight))
	maxWidth := 0
	for _, line := range frame.lines {
		maxWidth = max(maxWidth, runewidth.StringWidth(line))
	}
	v.column = min(v.column, max(0, maxWidth-columns))

	for _, line := range header {
		screen.WriteString(runewidth.Truncate(line, width, "") + "\r\n")
	}
	for i := 0; i < bodyHeight; i++ {
		if n := v.line + i; n < len(frame.lines) {
			line := runewidth.Truncate(runewidth.TruncateLeft(frame.lines[n], v.column, ""), columns, "")
			switch {
			case n == selected:
				line = runewidth.Truncate("> "+line, width, "")
				if color {
					line = boldText + line + resetStyle
				}
			case selected >= 0:
				line = runewidth.Truncate("  "+line, width, "")
			case color && v.column == 0:
				line = styleDiskLine(line)
			}
			screen.WriteString(line)
		}
		screen.WriteString("\r\n")
	}
	if height > 1 {
		line := reportLines(status)[0]
		screen.WriteString(runewidth.Truncate(line, width, "") + "\r\n")
	}
	help := "d Details   h Host device   ↑↓ Scroll   ←→ Pan   Backspace Back   q Quit"
	switch {
	case frame.help != "":
		help = frame.help
	case frame.choices != nil:
		help = "↑↓ Select   Enter Open   Backspace Back   q Quit"
	case frame.details:
		help = "d Summary   h Host device   ↑↓ Scroll   ←→ Pan   Backspace Back   q Quit"
	}
	screen.WriteString(runewidth.Truncate(help, width, ""))
	_, err := io.WriteString(output, screen.String())
	return err
}

func reportLines(report string) []string {
	return strings.Split(strings.Map(func(r rune) rune {
		if r != '\n' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimRight(report, "\n")), "\n")
}

func styleDiskLine(line string) string {
	switch {
	case strings.HasPrefix(line, "── "):
		return boldText + line + resetStyle
	case strings.HasPrefix(strings.TrimSpace(line), "VM disk "):
		vm, host, mapped := strings.Cut(line, "│")
		if mapped {
			return vmColor + vm + resetStyle + "│" + hostColor + host + resetStyle
		}
		return vmColor + line + resetStyle
	default:
		return line
	}
}
