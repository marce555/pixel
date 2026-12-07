package agent

import (
	"testing"

	"github.com/marce555/pixel/internal/llm"
)

func TestSelectChatProfile(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  llm.ExecutionProfile
	}{
		{"greeting", "Bonjour Pixel !", llm.ProfileRealtime},
		{"time_query", "Quelle heure est-il ?", llm.ProfileRealtime},
		{"music_cmd", "Mets de la musique électro", llm.ProfileRealtime},
		{"medium_explain", "Explique-moi comment fonctionne le cache KV en q8_0", llm.ProfileBalanced},
		{"medium_compare", "Quelle est la différence entre mmap et mlock sous Linux ?", llm.ProfileBalanced},
		{"long_spoken_question", "J'ai regardé un reportage ce matin sur la composition des produits chimiques utilisés lors des manifestations et je voulais savoir si selon toi cette publication va réellement changer la pratique sur le terrain ou si les choses vont rester bloquées.", llm.ProfileBalanced},
		{"high_code", "Débogue ce code Go qui fait un deadlock avec un mutex", llm.ProfileAnalytical},
		{"high_explicit", "Réfléchis bien avant de répondre à cette énigme logique", llm.ProfileAnalytical},
		{"high_architecture", "Propose une architecture optimale pour un pipeline RAG hybride", llm.ProfileAnalytical},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SelectChatProfile(tc.input)
			if got != tc.want {
				t.Fatalf("SelectChatProfile(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}
