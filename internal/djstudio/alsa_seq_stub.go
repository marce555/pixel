//go:build !linux || !cgo

package djstudio

import "fmt"

type alsaSeqBridge struct{}

func findPioneerFLX4ALSASeq() (int, int, string, bool) {
	return 0, 0, "", false
}

func openPioneerFLX4ALSASeq(_, _ int) (*alsaSeqBridge, error) {
	return nil, fmt.Errorf("ALSA Sequencer indisponible")
}

func (b *alsaSeqBridge) Write(_ []byte) (int, error) { return 0, nil }
func (b *alsaSeqBridge) PollRead(_ []byte, _ int) (int, bool) { return 0, false }
func (b *alsaSeqBridge) Close() error { return nil }
