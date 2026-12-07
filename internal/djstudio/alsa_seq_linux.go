//go:build linux && cgo

package djstudio

/*
#cgo pkg-config: alsa
#include <alsa/asoundlib.h>
#include <poll.h>
#include <stdlib.h>
#include <strings.h>

typedef struct {
    snd_seq_t *seq;
    int my_port;
    int hw_client;
    int hw_port;
    snd_midi_event_t *enc;
    snd_midi_event_t *dec;
} flx4_seq_t;

static int flx4_seq_find(int *out_client, int *out_port, char *out_name, int name_cap) {
    snd_seq_t *seq = NULL;
    if (snd_seq_open(&seq, "default", SND_SEQ_OPEN_DUPLEX, SND_SEQ_NONBLOCK) < 0) {
        return 0;
    }
    snd_seq_client_info_t *cinfo = NULL;
    snd_seq_port_info_t *pinfo = NULL;
    snd_seq_client_info_malloc(&cinfo);
    snd_seq_port_info_malloc(&pinfo);
    if (!cinfo || !pinfo) {
        if (cinfo) snd_seq_client_info_free(cinfo);
        if (pinfo) snd_seq_port_info_free(pinfo);
        snd_seq_close(seq);
        return 0;
    }

    int found = 0;
    snd_seq_client_info_set_client(cinfo, -1);
    while (!found && snd_seq_query_next_client(seq, cinfo) >= 0) {
        int cid = snd_seq_client_info_get_client(cinfo);
        const char *cname = snd_seq_client_info_get_name(cinfo);
        if (!cname) continue;
        if (strcasestr(cname, "DDJ-FLX4") == NULL && strcasestr(cname, "FLX4") == NULL) {
            continue;
        }
        // Ignore our own client name
        if (strcasestr(cname, "Pixel-DJ") != NULL) {
            continue;
        }
        snd_seq_port_info_set_client(pinfo, cid);
        snd_seq_port_info_set_port(pinfo, -1);
        while (snd_seq_query_next_port(seq, pinfo) >= 0) {
            unsigned int caps = snd_seq_port_info_get_capability(pinfo);
            unsigned int need = SND_SEQ_PORT_CAP_READ | SND_SEQ_PORT_CAP_SUBS_READ;
            if ((caps & need) == need) {
                *out_client = cid;
                *out_port = snd_seq_port_info_get_port(pinfo);
                const char *pname = snd_seq_port_info_get_name(pinfo);
                snprintf(out_name, name_cap, "%s (%d:%d)", pname ? pname : cname, *out_client, *out_port);
                found = 1;
                break;
            }
        }
    }

    snd_seq_client_info_free(cinfo);
    snd_seq_port_info_free(pinfo);
    snd_seq_close(seq);
    return found;
}

static flx4_seq_t* flx4_seq_open_bridge(int hw_client, int hw_port) {
    flx4_seq_t *s = (flx4_seq_t*)calloc(1, sizeof(flx4_seq_t));
    if (!s) return NULL;
    if (snd_seq_open(&s->seq, "default", SND_SEQ_OPEN_DUPLEX, SND_SEQ_NONBLOCK) < 0) {
        free(s);
        return NULL;
    }
    snd_seq_set_client_name(s->seq, "Pixel-DJ-Studio");
    s->my_port = snd_seq_create_simple_port(
        s->seq,
        "DDJ-FLX4 Bridge",
        SND_SEQ_PORT_CAP_READ | SND_SEQ_PORT_CAP_SUBS_READ | SND_SEQ_PORT_CAP_WRITE | SND_SEQ_PORT_CAP_SUBS_WRITE,
        SND_SEQ_PORT_TYPE_MIDI_GENERIC | SND_SEQ_PORT_TYPE_APPLICATION
    );
    if (s->my_port < 0) {
        snd_seq_close(s->seq);
        free(s);
        return NULL;
    }
    s->hw_client = hw_client;
    s->hw_port = hw_port;

    if (snd_seq_connect_from(s->seq, s->my_port, hw_client, hw_port) < 0) {
        snd_seq_delete_simple_port(s->seq, s->my_port);
        snd_seq_close(s->seq);
        free(s);
        return NULL;
    }
    // Subscribe output to controller LEDs/SysEx as well (best-effort)
    snd_seq_connect_to(s->seq, s->my_port, hw_client, hw_port);

    // Also subscribe to System Announce (0:1) so we detect USB unplug immediately
    snd_seq_connect_from(s->seq, s->my_port, SND_SEQ_CLIENT_SYSTEM, SND_SEQ_PORT_SYSTEM_ANNOUNCE);

    if (snd_midi_event_new(512, &s->enc) < 0 || snd_midi_event_new(512, &s->dec) < 0) {
        if (s->enc) snd_midi_event_free(s->enc);
        if (s->dec) snd_midi_event_free(s->dec);
        snd_seq_delete_simple_port(s->seq, s->my_port);
        snd_seq_close(s->seq);
        free(s);
        return NULL;
    }
    snd_midi_event_no_status(s->enc, 1);
    snd_midi_event_no_status(s->dec, 1);
    return s;
}

static void flx4_seq_close_bridge(flx4_seq_t *s) {
    if (!s) return;
    if (s->enc) snd_midi_event_free(s->enc);
    if (s->dec) snd_midi_event_free(s->dec);
    if (s->seq) {
        if (s->my_port >= 0) snd_seq_delete_simple_port(s->seq, s->my_port);
        snd_seq_close(s->seq);
    }
    free(s);
}

static int flx4_seq_write_bytes(flx4_seq_t *s, const unsigned char *buf, int len) {
    if (!s || !s->seq || !s->enc || len <= 0) return -1;
    snd_midi_event_reset_encode(s->enc);
    int offset = 0;
    while (offset < len) {
        snd_seq_event_t ev;
        snd_seq_ev_clear(&ev);
        long consumed = snd_midi_event_encode(s->enc, buf + offset, len - offset, &ev);
        if (consumed <= 0) {
            offset++;
            continue;
        }
        offset += (int)consumed;
        if (ev.type != SND_SEQ_EVENT_NONE) {
            snd_seq_ev_set_source(&ev, s->my_port);
            snd_seq_ev_set_subs(&ev);
            snd_seq_ev_set_direct(&ev);
            snd_seq_event_output(s->seq, &ev);
        }
    }
    snd_seq_drain_output(s->seq);
    return 0;
}

// Returns >0 bytes written to out_buf, 0 on timeout, -2 if controller unplugged
static int flx4_seq_poll_read(flx4_seq_t *s, unsigned char *out_buf, int max_len, int timeout_ms) {
    if (!s || !s->seq || !s->dec) return -1;
    struct pollfd pfd;
    if (snd_seq_poll_descriptors(s->seq, &pfd, 1, POLLIN) <= 0) {
        return -1;
    }
    int pr = poll(&pfd, 1, timeout_ms);
    if (pr <= 0) return 0;

    int total = 0;
    snd_seq_event_t *ev = NULL;
    while (max_len - total >= 32 && snd_seq_event_input(s->seq, &ev) >= 0 && ev != NULL) {
        if ((ev->type == SND_SEQ_EVENT_CLIENT_EXIT || ev->type == SND_SEQ_EVENT_PORT_EXIT) &&
            ev->data.addr.client == s->hw_client) {
            return -2;
        }
        long decoded = snd_midi_event_decode(s->dec, out_buf + total, max_len - total, ev);
        if (decoded > 0) {
            total += (int)decoded;
        }
    }
    return total;
}
*/
import "C"
import (
	"fmt"
	"unsafe"
)

type alsaSeqBridge struct {
	ptr *C.flx4_seq_t
}

func findPioneerFLX4ALSASeq() (client int, port int, label string, found bool) {
	var cClient, cPort C.int
	nameBuf := make([]byte, 128)
	ok := C.flx4_seq_find(&cClient, &cPort, (*C.char)(unsafe.Pointer(&nameBuf[0])), C.int(len(nameBuf)))
	if ok == 0 {
		return 0, 0, "", false
	}
	n := 0
	for n < len(nameBuf) && nameBuf[n] != 0 {
		n++
	}
	return int(cClient), int(cPort), string(nameBuf[:n]), true
}

func openPioneerFLX4ALSASeq(client, port int) (*alsaSeqBridge, error) {
	ptr := C.flx4_seq_open_bridge(C.int(client), C.int(port))
	if ptr == nil {
		return nil, fmt.Errorf("échec ouverture ALSA Sequencer (%d:%d)", client, port)
	}
	return &alsaSeqBridge{ptr: ptr}, nil
}

func (b *alsaSeqBridge) Write(data []byte) (int, error) {
	if b == nil || b.ptr == nil || len(data) == 0 {
		return 0, nil
	}
	rc := C.flx4_seq_write_bytes(b.ptr, (*C.uchar)(unsafe.Pointer(&data[0])), C.int(len(data)))
	if rc < 0 {
		return 0, fmt.Errorf("erreur écriture ALSA Sequencer")
	}
	return len(data), nil
}

func (b *alsaSeqBridge) PollRead(buf []byte, timeoutMs int) (int, bool) {
	if b == nil || b.ptr == nil || len(buf) == 0 {
		return 0, false
	}
	n := int(C.flx4_seq_poll_read(b.ptr, (*C.uchar)(unsafe.Pointer(&buf[0])), C.int(len(buf)), C.int(timeoutMs)))
	if n == -2 {
		return 0, true // unplugged
	}
	if n < 0 {
		return 0, false
	}
	return n, false
}

func (b *alsaSeqBridge) Close() error {
	if b != nil && b.ptr != nil {
		C.flx4_seq_close_bridge(b.ptr)
		b.ptr = nil
	}
	return nil
}
