package djstudio

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	alphaThetaVendorHex  = "2B73"
	flx4ProductHexPadded = "0045"
)

// flx4KeepAliveSysEx is the Pioneer DDJ-FLX4 keep-alive & control-state query SysEx frame.
var flx4KeepAliveSysEx = []byte{0xF0, 0x00, 0x40, 0x05, 0x00, 0x00, 0x04, 0x05, 0x00, 0x50, 0x02, 0xF7}

// FindPioneerFLX4RawMIDI locates a connected AlphaTheta / Pioneer DDJ-FLX4 ALSA rawmidi device node on Linux.
func FindPioneerFLX4RawMIDI() (string, bool) {
	return findPioneerFLX4InSysfs("/sys/class/sound", "/dev/snd")
}

func findPioneerFLX4InSysfs(sysSoundDir, devSndDir string) (string, bool) {
	entries, err := os.ReadDir(sysSoundDir)
	if err != nil {
		return "", false
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "card") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)

	for _, cardName := range names {
		cardDir := filepath.Join(sysSoundDir, cardName)
		idBytes, _ := os.ReadFile(filepath.Join(cardDir, "id"))
		ueventBytes, _ := os.ReadFile(filepath.Join(cardDir, "device", "uevent"))
		if len(ueventBytes) == 0 {
			ueventBytes, _ = os.ReadFile(filepath.Join(cardDir, "uevent"))
		}
		if !IsPioneerFLX4Sysfs(string(idBytes), string(ueventBytes)) {
			continue
		}

		subEntries, err := os.ReadDir(cardDir)
		if err != nil {
			continue
		}
		var midiDevs []string
		for _, sub := range subEntries {
			n := sub.Name()
			if strings.HasPrefix(n, "midiC") {
				midiDevs = append(midiDevs, n)
			}
		}
		sort.Strings(midiDevs)
		for _, mName := range midiDevs {
			devPath := filepath.Join(devSndDir, mName)
			if _, statErr := os.Stat(devPath); statErr == nil {
				return devPath, true
			}
		}
	}
	return "", false
}

// IsPioneerFLX4Sysfs checks whether a Linux sound card sysfs id/uevent matches Pioneer DDJ-FLX4 (2B73:0045).
func IsPioneerFLX4Sysfs(cardID, uevent string) bool {
	upID := strings.ToUpper(strings.TrimSpace(cardID))
	if strings.Contains(upID, "DDJFLX4") || strings.Contains(upID, "DDJ-FLX4") || upID == "FLX4" {
		return true
	}
	upUev := strings.ToUpper(uevent)
	if strings.Contains(upUev, "V"+alphaThetaVendorHex+"P"+flx4ProductHexPadded) {
		return true
	}
	if strings.Contains(upUev, "PRODUCT="+alphaThetaVendorHex+"/45/") || strings.Contains(upUev, "PRODUCT="+alphaThetaVendorHex+"/"+flx4ProductHexPadded+"/") {
		return true
	}
	return strings.Contains(upUev, "DDJ-FLX4")
}

// MIDIStreamParser reassembles arbitrary MIDI byte chunks (including Running Status & SysEx) into discrete MIDI messages.
type MIDIStreamParser struct {
	runningStatus byte
	expectedData  int
	dataBuf       []int
	inSysEx       bool
	sysExBuf      []int
}

func midiDataBytesForStatus(st byte) int {
	switch {
	case st >= 0x80 && st <= 0xBF:
		return 2
	case st >= 0xC0 && st <= 0xDF:
		return 1
	case st >= 0xE0 && st <= 0xEF:
		return 2
	case st == 0xF1 || st == 0xF3:
		return 1
	case st == 0xF2:
		return 2
	default:
		return 0
	}
}

// Feed consumes raw MIDI bytes and returns all completed MIDI messages.
func (p *MIDIStreamParser) Feed(chunk []byte) [][]int {
	var out [][]int
	for _, b := range chunk {
		// System Real-Time messages (0xF8..0xFF) can interleave anywhere without altering Running Status or SysEx
		if b >= 0xF8 {
			out = append(out, []int{int(b)})
			continue
		}

		if b == 0xF0 {
			p.inSysEx = true
			p.runningStatus = 0
			p.expectedData = 0
			p.dataBuf = p.dataBuf[:0]
			p.sysExBuf = append(p.sysExBuf[:0], 0xF0)
			continue
		}

		if b == 0xF7 {
			if p.inSysEx {
				p.sysExBuf = append(p.sysExBuf, 0xF7)
				msg := make([]int, len(p.sysExBuf))
				copy(msg, p.sysExBuf)
				out = append(out, msg)
				p.inSysEx = false
				p.sysExBuf = p.sysExBuf[:0]
			}
			continue
		}

		if b >= 0x80 {
			p.inSysEx = false
			p.sysExBuf = p.sysExBuf[:0]
			p.dataBuf = p.dataBuf[:0]

			need := midiDataBytesForStatus(b)
			if b <= 0xEF {
				p.runningStatus = b
			} else {
				p.runningStatus = 0
			}
			p.expectedData = need
			if need == 0 {
				out = append(out, []int{int(b)})
			} else {
				p.dataBuf = append(p.dataBuf, int(b))
			}
			continue
		}

		// Data byte (0x00..0x7F)
		if p.inSysEx {
			if len(p.sysExBuf) < 512 {
				p.sysExBuf = append(p.sysExBuf, int(b))
			}
			continue
		}

		if len(p.dataBuf) == 0 && p.runningStatus >= 0x80 && p.runningStatus <= 0xEF {
			p.expectedData = midiDataBytesForStatus(p.runningStatus)
			p.dataBuf = append(p.dataBuf, int(p.runningStatus))
		}
		if p.expectedData > 0 && len(p.dataBuf) > 0 {
			p.dataBuf = append(p.dataBuf, int(b))
			if len(p.dataBuf) == 1+p.expectedData {
				msg := make([]int, len(p.dataBuf))
				copy(msg, p.dataBuf)
				out = append(out, msg)
				p.dataBuf = p.dataBuf[:0]
			}
		}
	}
	return out
}

func (h *Handler) writeFLX4Raw(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	h.flx4WriteMu.Lock()
	defer h.flx4WriteMu.Unlock()

	h.flx4Mu.Lock()
	activeWriter := h.flx4Writer
	h.flx4Mu.Unlock()

	if activeWriter != nil {
		_, err := activeWriter.Write(data)
		return err
	}

	if seqClient, seqPort, _, seqFound := findPioneerFLX4ALSASeq(); seqFound {
		br, err := openPioneerFLX4ALSASeq(seqClient, seqPort)
		if err == nil {
			defer br.Close()
			_, wErr := br.Write(data)
			return wErr
		}
	}

	devPath, found := FindPioneerFLX4RawMIDI()
	if !found {
		return fmt.Errorf("Pioneer DDJ-FLX4 non connectée")
	}
	f, err := os.OpenFile(devPath, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(data)
	return err
}

func (h *Handler) handleFLX4Status(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	h.flx4Mu.Lock()
	alreadyActive := h.flx4Writer != nil
	h.flx4Mu.Unlock()

	_, _, seqLabel, seqFound := findPioneerFLX4ALSASeq()
	devPath, rawFound := FindPioneerFLX4RawMIDI()

	found := seqFound || rawFound
	device := seqLabel
	if device == "" {
		device = devPath
	}

	readable := alreadyActive || seqFound
	if !readable && rawFound {
		if f, err := os.OpenFile(devPath, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
			readable = true
			_ = f.Close()
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"supported":  true,
		"model":      "Pioneer DDJ-FLX4",
		"vendor_id":  "0x2b73",
		"product_id": "0x0045",
		"found":      found,
		"device":     device,
		"readable":   readable,
		"active":     alreadyActive,
	})
}

func buildFLX4InitSequence() []byte {
	initSeq := make([]byte, 0, len(flx4KeepAliveSysEx)+30)
	initSeq = append(initSeq, flx4KeepAliveSysEx...)
	initSeq = append(initSeq,
		0x9F, 0x00, 0x7F, // Deck 1 track loaded animation
		0x9F, 0x01, 0x7F, // Deck 2 track loaded animation
		0x90, 0x1B, 0x7F, // Deck 1 Hot Cue pad mode LED
		0x91, 0x1B, 0x7F, // Deck 2 Hot Cue pad mode LED
		0x90, 0x10, 0x7F, // Deck 1 Loop In LED
		0x90, 0x11, 0x7F, // Deck 1 Loop Out LED
		0x91, 0x10, 0x7F, // Deck 2 Loop In LED
		0x91, 0x11, 0x7F, // Deck 2 Loop Out LED
		0xB0, 0x02, 0x00, // Clear Deck 1 VU meter
		0xB1, 0x02, 0x00, // Clear Deck 2 VU meter
	)
	return initSeq
}

func (h *Handler) handleFLX4Events(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	// Release any stale SSE stream from a previous page reload
	h.flx4Mu.Lock()
	prevCancel := h.flx4Cancel
	h.flx4Mu.Unlock()
	if prevCancel != nil {
		prevCancel()
		time.Sleep(25 * time.Millisecond)
	}

	// 1. Primary Linux transport: ALSA Sequencer (multi-client, coexists with PipeWire/Chromium/WebMIDI, supports SysEx)
	var seqBr *alsaSeqBridge
	var rawFile *os.File
	writable := false

	if seqClient, seqPort, _, seqFound := findPioneerFLX4ALSASeq(); seqFound {
		if br, err := openPioneerFLX4ALSASeq(seqClient, seqPort); err == nil {
			seqBr = br
			writable = true
		}
	}

	// 2. Fallback: direct ALSA RawMIDI node (/dev/snd/midiC*D*)
	if seqBr == nil {
		devPath, found := FindPioneerFLX4RawMIDI()
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "Pioneer DDJ-FLX4 non détectée sur USB MIDI"})
			return
		}
		f, err := os.OpenFile(devPath, os.O_RDWR|syscall.O_NONBLOCK, 0)
		if err == nil {
			rawFile = f
			writable = true
		} else {
			f, err = os.OpenFile(devPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				writeJSON(w, http.StatusForbidden, map[string]string{
					"error": fmt.Sprintf("Impossible d'ouvrir %s (%v)", devPath, err),
				})
				return
			}
			rawFile = f
		}
	}

	var activeWriter io.Writer
	if seqBr != nil {
		activeWriter = seqBr
	} else if writable && rawFile != nil {
		activeWriter = rawFile
	}

	var closeOnce sync.Once
	doneCh := make(chan struct{})
	stopStream := func() {
		closeOnce.Do(func() {
			close(doneCh)
			if activeWriter != nil {
				h.flx4WriteMu.Lock()
				_, _ = activeWriter.Write([]byte{0xB0, 0x02, 0x00, 0xB1, 0x02, 0x00})
				h.flx4WriteMu.Unlock()
			}
			h.flx4Mu.Lock()
			if h.flx4Writer == activeWriter {
				h.flx4Writer = nil
				h.flx4Cancel = nil
			}
			h.flx4Mu.Unlock()
			if seqBr != nil {
				_ = seqBr.Close()
			}
			if rawFile != nil {
				_ = rawFile.Close()
			}
		})
	}
	defer stopStream()

	h.flx4Mu.Lock()
	h.flx4Writer = activeWriter
	h.flx4Cancel = stopStream
	h.flx4Mu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	_, _ = fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	msgCh := make(chan [][]int, 256)
	go func() {
		defer close(msgCh)
		var parser MIDIStreamParser
		buf := make([]byte, 4096)
		for {
			select {
			case <-doneCh:
				return
			default:
			}

			var n int
			if seqBr != nil {
				var unplugged bool
				n, unplugged = seqBr.PollRead(buf, 25)
				if unplugged {
					return
				}
				if n <= 0 {
					continue
				}
			} else if rawFile != nil {
				var errR error
				n, errR = rawFile.Read(buf)
				if errR != nil {
					if errors.Is(errR, syscall.EAGAIN) || errors.Is(errR, syscall.EWOULDBLOCK) {
						time.Sleep(4 * time.Millisecond)
						continue
					}
					return
				}
				if n <= 0 {
					time.Sleep(4 * time.Millisecond)
					continue
				}
			} else {
				return
			}

			msgs := parser.Feed(buf[:n])
			filtered := msgs[:0]
			for _, m := range msgs {
				if len(m) > 0 && m[0] != 0xF0 {
					filtered = append(filtered, m)
				}
			}
			if len(filtered) == 0 {
				continue
			}
			batch := make([][]int, len(filtered))
			copy(batch, filtered)
			select {
			case msgCh <- batch:
			default:
			}
		}
	}()

	if activeWriter != nil {
		// Brief delay after opening reader goroutine so initial hardware state dump is captured
		time.Sleep(15 * time.Millisecond)
		_ = h.writeFLX4Raw(buildFLX4InitSequence())

		go func() {
			tk := time.NewTicker(200 * time.Millisecond)
			defer tk.Stop()
			for {
				select {
				case <-doneCh:
					return
				case <-tk.C:
					_ = h.writeFLX4Raw(flx4KeepAliveSysEx)
				}
			}
		}()
	}

	keepAlive := time.NewTicker(15 * time.Second)
	defer keepAlive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-doneCh:
			return
		case <-keepAlive.C:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case batch, open := <-msgCh:
			if !open {
				return
			}
		drainLoop:
			for len(batch) < 256 {
				select {
				case more, ok2 := <-msgCh:
					if !ok2 {
						break drainLoop
					}
					batch = append(batch, more...)
				default:
					break drainLoop
				}
			}
			payload, _ := json.Marshal(map[string]any{"messages": batch})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
			flusher.Flush()
		}
	}
}

func (h *Handler) handleFLX4Send(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var body struct {
		Bytes []byte `json:"bytes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Bytes) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "trame MIDI invalide"})
		return
	}
	if len(body.Bytes) > 1024 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "trame MIDI trop longue"})
		return
	}
	if err := h.writeFLX4Raw(body.Bytes); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
