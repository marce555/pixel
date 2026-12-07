package djstudio

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	herculesVendorHex  = "000006F8"
	herculesMK2ProdHex = "0000B100"
)

// FindHerculesMK2Hidraw locates a connected Hercules DJ Console MK2 USB HID device node on Linux.
func FindHerculesMK2Hidraw() (string, bool) {
	return findHerculesMK2InSysfs("/sys/class/hidraw", "/dev")
}

func findHerculesMK2InSysfs(sysClassDir, devDir string) (string, bool) {
	entries, err := os.ReadDir(sysClassDir)
	if err != nil {
		return "", false
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "hidraw") {
			continue
		}
		ueventPath := filepath.Join(sysClassDir, name, "device", "uevent")
		b, err := os.ReadFile(ueventPath)
		if err != nil {
			continue
		}
		if IsHerculesMK2Uevent(string(b)) {
			devPath := filepath.Join(devDir, name)
			if _, statErr := os.Stat(devPath); statErr == nil {
				return devPath, true
			}
		}
	}
	return "", false
}

// IsHerculesMK2Uevent checks whether a Linux hidraw uevent matches Guillemot Hercules MK2 (06F8:B100).
func IsHerculesMK2Uevent(uevent string) bool {
	up := strings.ToUpper(uevent)
	if strings.Contains(up, herculesVendorHex) && strings.Contains(up, herculesMK2ProdHex) {
		return true
	}
	return strings.Contains(up, "HERCULES") && strings.Contains(up, "MK2")
}

func (h *Handler) handleHIDStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	devPath, found := FindHerculesMK2Hidraw()
	readable := false
	if found {
		if f, err := os.OpenFile(devPath, os.O_RDONLY, 0); err == nil {
			readable = true
			_ = f.Close()
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"supported": true,
		"model":     "Hercules DJ Console MK2 HID",
		"vendor_id": "0x06f8",
		"product_id": "0xb100",
		"found":     found,
		"device":    devPath,
		"readable":  readable,
	})
}

func (h *Handler) handleHIDEvents(w http.ResponseWriter, r *http.Request) {
	devPath, found := FindHerculesMK2Hidraw()
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Hercules DJ Console MK2 non détectée sur USB HID"})
		return
	}
	f, err := os.OpenFile(devPath, os.O_RDONLY, 0)
	if err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": fmt.Sprintf("Accès refusé à %s (%v) — utilise le bouton 🎛 MK2 HID (WebHID) ou ajoute une règle udev", devPath, err),
		})
		return
	}
	defer f.Close()

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher.Flush()

	type pktEvent struct {
		ReportID int   `json:"report_id"`
		Bytes    []int `json:"bytes"`
	}

	pktCh := make(chan pktEvent, 64)
	var closeOnce sync.Once
	stopRead := func() {
		closeOnce.Do(func() { _ = f.Close() })
	}

	go func() {
		defer close(pktCh)
		buf := make([]byte, 64)
		for {
			n, errR := f.Read(buf)
			if errR != nil || n <= 0 {
				return
			}
			// Linux hidraw prepends Report ID 0x01 if descriptor uses numbered reports
			reportID := 1
			payload := buf[:n]
			if n >= 21 && buf[0] == 0x01 {
				reportID = 1
				payload = buf[1:n]
			} else if n >= 20 {
				reportID = 1
				payload = buf[:n]
			}
			ints := make([]int, len(payload))
			for i, b := range payload {
				ints[i] = int(b)
			}
			select {
			case pktCh <- pktEvent{ReportID: reportID, Bytes: ints}:
			default:
			}
		}
	}()

	keepAlive := time.NewTicker(15 * time.Second)
	defer keepAlive.Stop()

	for {
		select {
		case <-r.Context().Done():
			stopRead()
			return
		case <-keepAlive.C:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case pkt, open := <-pktCh:
			if !open {
				return
			}
			b, _ := json.Marshal(pkt)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
		}
	}
}

func (h *Handler) handleHIDLEDs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var body struct {
		Bytes []byte `json:"bytes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Bytes) < 3 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "trame LED invalide"})
		return
	}
	devPath, found := FindHerculesMK2Hidraw()
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "MK2 non connectée"})
		return
	}
	f, err := os.OpenFile(devPath, os.O_WRONLY, 0)
	if err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	defer f.Close()

	// Report ID 0x00 + 3 LED bytes (Mixxx cache_out[0] = [0x00, b1, b2, b3])
	out := []byte{0x00, body.Bytes[0], body.Bytes[1], body.Bytes[2]}
	if _, err := f.Write(out); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
