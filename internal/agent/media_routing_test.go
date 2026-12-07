package agent

import (
	"context"
	"testing"

	"github.com/marce555/pixel/internal/scheduler"
)

func TestDetectDirectMusicPlayAndStopIntents(t *testing.T) {
	playCases := []struct {
		input string
		want  string
	}{
		{
			input: "fait moi écouter Planet Rock (Afrika Bambaataa)",
			want:  "Planet Rock (Afrika Bambaataa)",
		},
		{
			input: "ok arrêt et fait moi écouter Songs in the Key of Life (Stevie Wonder)",
			want:  "Songs in the Key of Life (Stevie Wonder)",
		},
		{
			input: "arrête la musique et mets du Stevie Wonder",
			want:  "du Stevie Wonder",
		},
		{
			input: "stop et joue Don't Stop Me Now de Queen",
			want:  "Don't Stop Me Now de Queen",
		},
		{
			input: "coupe ça et fais-moi écouter Coldplay - Clocks sur mon pc",
			want:  "Coldplay - Clocks",
		},
	}

	for _, tc := range playCases {
		got, ok := detectDirectMusicPlayIntent(tc.input)
		if !ok || got != tc.want {
			t.Fatalf("detectDirectMusicPlayIntent(%q) = (%q, %v), want (%q, true)", tc.input, got, ok, tc.want)
		}
		if ctrl, isCtrl := detectMediaControlIntent(tc.input); isCtrl {
			t.Fatalf("compound hot-switch %q must NOT be trapped as control %q", tc.input, ctrl)
		}
	}

	stopCases := []string{
		"ok arrêt",
		"ok arrête",
		"arrête ça",
		"coupe ça",
		"stop la musique",
		"arrête la lecture",
	}
	for _, s := range stopCases {
		if _, isPlay := detectDirectMusicPlayIntent(s); isPlay {
			t.Fatalf("pure stop %q should not match direct music play", s)
		}
		cmd, ok := detectMediaControlIntent(s)
		if !ok || cmd != "stop" {
			t.Fatalf("detectMediaControlIntent(%q) = (%q, %v), want (stop, true)", s, cmd, ok)
		}
	}

	// Tricky song titles containing control words must NOT be misclassified as transport controls.
	for _, title := range []string{
		"Don't Stop Me Now - Queen",
		"Coldplay - Viva La Vida",
		"Play That Funky Music",
		"Stop Crying Your Heart Out - Oasis",
		"Songs in the Key of Life (Stevie Wonder)",
	} {
		if ctrl, isCtrl := classifyMediaControlQuery(title); isCtrl {
			t.Fatalf("song title %q must NOT be classified as control %q", title, ctrl)
		}
	}

	// Compilations & informative queries must still bypass direct single-track fast-path.
	for _, nonDirect := range []string{
		"lance une compilation des années 80",
		"lance une recherche sur Stevie Wonder",
		"quels sont les titres de Songs in the Key of Life ?",
		"mets en pause",
	} {
		if q, ok := detectDirectMusicPlayIntent(nonDirect); ok {
			t.Fatalf("non-direct query %q should not match detectDirectMusicPlayIntent (got %q)", nonDirect, q)
		}
	}
}

func TestHandleMediaAction_HotSwitchCancelsCurrentTrack(t *testing.T) {
	sched := scheduler.NewScheduler()
	oldTask := sched.EnqueueWithDevice("play_music", "Lecture de : Planet Rock", "Planet Rock", 0, "pc")
	oldTask.Status = scheduler.StatusRunning

	ag := &SuperiorAgent{
		scheduler: sched,
		webAgent:  NewWebAgent(),
	}

	input := "ok arrêt et fait moi écouter Songs in the Key of Life (Stevie Wonder)"
	q, ok := detectDirectMusicPlayIntent(input)
	if !ok {
		t.Fatalf("expected direct music play intent for %q", input)
	}

	_, err := ag.handleMediaAction(WithClientDevice(context.Background(), "pc"), input, RouterResponse{
		Action: "media",
		Query:  q,
	})
	if err != nil {
		t.Fatalf("handleMediaAction returned error: %v", err)
	}

	if oldTask.Status != scheduler.StatusCancelled {
		t.Fatalf("expected previous playing task to be cancelled on hot-switch, got %s", oldTask.Status)
	}

	var foundNew bool
	for _, tk := range sched.GetTasks() {
		if tk.Type == "play_music" && tk.Payload == "Songs in the Key of Life (Stevie Wonder)" && tk.Status != scheduler.StatusCancelled {
			foundNew = true
		}
	}
	if !foundNew {
		t.Fatalf("expected new Stevie Wonder play_music task to be enqueued cleanly, tasks=%+v", sched.GetTasks())
	}
}
