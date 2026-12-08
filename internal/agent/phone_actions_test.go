package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type mockPhoneBroadcaster struct {
	events []struct {
		device  string
		message string
	}
}

func (m *mockPhoneBroadcaster) BroadcastToDevice(device string, message string) {
	m.events = append(m.events, struct {
		device  string
		message string
	}{device: device, message: message})
}

func (m *mockPhoneBroadcaster) lastPhoneAction(t *testing.T) (PhoneAction, bool) {
	t.Helper()
	for i := len(m.events) - 1; i >= 0; i-- {
		ev := m.events[i]
		if ev.device == "android" && strings.HasPrefix(ev.message, "PHONE_ACTION:") {
			var act PhoneAction
			if err := json.Unmarshal([]byte(strings.TrimPrefix(ev.message, "PHONE_ACTION:")), &act); err != nil {
				t.Fatalf("failed to unmarshal PHONE_ACTION: %v", err)
			}
			return act, true
		}
	}
	return PhoneAction{}, false
}

func TestPhoneNavigationIntentsAndPlaces(t *testing.T) {
	cases := []struct {
		input     string
		wantOK    bool
		wantDest  string
		wantAlias string
		wantMode  string
	}{
		{"Conduis-moi à la maison", true, "maison", "maison", "d"},
		{"conduit moi chez moi", true, "maison", "maison", "d"},
		{"Emmène-moi au travail", true, "travail", "travail", "d"},
		{"Pixel, guide-moi au bureau", true, "travail", "travail", "d"},
		{"Conduis-moi au 15 rue de la Paix, Paris", true, "15 rue de la Paix, Paris", "", "d"},
		{"Itinéraire vers la Tour Eiffel à pied", true, "Tour Eiffel", "", "w"},
		{"Lance Maps vers Colombes à vélo", true, "Colombes", "", "b"},
		{"Mon travail avance bien aujourd'hui", false, "", "", ""},
		{"Cette idée conduit à une contradiction", false, "", "", ""},
	}

	for _, tc := range cases {
		dest, alias, mode, ok := detectPhoneNavigateIntent(tc.input)
		if ok != tc.wantOK {
			t.Errorf("detectPhoneNavigateIntent(%q) ok=%v, want %v (dest=%q, alias=%q)", tc.input, ok, tc.wantOK, dest, alias)
			continue
		}
		if !ok {
			continue
		}
		if dest != tc.wantDest || alias != tc.wantAlias || mode != tc.wantMode {
			t.Errorf("detectPhoneNavigateIntent(%q) = (%q, %q, %q), want (%q, %q, %q)",
				tc.input, dest, alias, mode, tc.wantDest, tc.wantAlias, tc.wantMode)
		}
	}

	// Test save_place + resolved navigation broadcast
	sup := &SuperiorAgent{}
	bc := &mockPhoneBroadcaster{}
	sup.SetDeviceBroadcaster(bc)

	handled, reply := sup.tryHandlePhoneAction(context.Background(), "Enregistre mon adresse maison : 12 rue Victor Hugo, Colombes")
	if !handled || !strings.Contains(reply, "12 rue Victor Hugo, Colombes") {
		t.Fatalf("expected save_place handled, got (%v, %q)", handled, reply)
	}
	saveAct, ok := bc.lastPhoneAction(t)
	if !ok || saveAct.Action != "save_place" || saveAct.Params["alias"] != "maison" {
		t.Fatalf("unexpected save_place action: %+v", saveAct)
	}

	handled, reply = sup.tryHandlePhoneAction(context.Background(), "Conduis-moi à la maison")
	if !handled || !strings.Contains(reply, "12 rue Victor Hugo, Colombes") {
		t.Fatalf("expected resolved navigate reply, got (%v, %q)", handled, reply)
	}
	navAct, ok := bc.lastPhoneAction(t)
	if !ok || navAct.Action != "navigate" || navAct.Params["destination"] != "12 rue Victor Hugo, Colombes" || navAct.Params["alias"] != "maison" {
		t.Fatalf("unexpected navigate action: %+v", navAct)
	}
}

func TestPhoneIncomingSMSReadReplyAndConfirm(t *testing.T) {
	sup := &SuperiorAgent{}
	bc := &mockPhoneBroadcaster{}
	sup.SetDeviceBroadcaster(bc)

	ann := sup.RecordIncomingSMS("Alice", "+33611223344", "Tu rentres vers quelle heure ?", time.Now())
	if !strings.Contains(ann, "Alice") || !strings.Contains(ann, "Tu rentres") {
		t.Fatalf("unexpected announcement: %q", ann)
	}

	// 1. Read last SMS
	handled, reply := sup.tryHandlePhoneAction(context.Background(), "Lis mon dernier SMS")
	if !handled || !strings.Contains(reply, "Alice") || !strings.Contains(reply, "Tu rentres") {
		t.Fatalf("unexpected read SMS reply: (%v, %q)", handled, reply)
	}

	// 2. Reply to last SMS -> asks confirmation first
	handled, reply = sup.tryHandlePhoneAction(context.Background(), "Réponds-lui que j'arrive dans 10 minutes")
	if !handled || !strings.Contains(reply, "Alice") || !strings.Contains(reply, "J'arrive dans 10 minutes") {
		t.Fatalf("expected confirmation prompt, got (%v, %q)", handled, reply)
	}
	if _, sent := bc.lastPhoneAction(t); sent {
		t.Fatalf("SMS must NOT be sent before user confirmation")
	}

	// 3. Edit draft before confirming
	handled, reply = sup.tryHandlePhoneAction(context.Background(), "Non, dis plutôt que j'arrive dans 15 minutes")
	if !handled || !strings.Contains(reply, "J'arrive dans 15 minutes") {
		t.Fatalf("expected updated draft prompt, got (%v, %q)", handled, reply)
	}

	// 4. Confirm -> emits PHONE_ACTION send_sms to android
	handled, reply = sup.tryHandlePhoneAction(context.Background(), "Oui envoie")
	if !handled || !strings.Contains(reply, "j'envoie le SMS à Alice") {
		t.Fatalf("expected send confirmation, got (%v, %q)", handled, reply)
	}
	act, ok := bc.lastPhoneAction(t)
	if !ok || act.Action != "send_sms" || act.Params["phone_number"] != "+33611223344" || act.Params["message"] != "J'arrive dans 15 minutes" {
		t.Fatalf("unexpected send_sms action: %+v", act)
	}
}

func TestPhoneSendSMSNamedContactAndTwoStepDictation(t *testing.T) {
	sup := &SuperiorAgent{}
	bc := &mockPhoneBroadcaster{}
	sup.SetDeviceBroadcaster(bc)

	// Step 1: recipient only
	handled, reply := sup.tryHandlePhoneAction(context.Background(), "Envoie un SMS à Maëva")
	if !handled || !strings.Contains(reply, "Quel message") || !strings.Contains(reply, "Maëva") {
		t.Fatalf("expected message prompt, got (%v, %q)", handled, reply)
	}

	// Step 2: dictate message
	handled, reply = sup.tryHandlePhoneAction(context.Background(), "Je passe te chercher à 18h")
	if !handled || !strings.Contains(reply, "Maëva") || !strings.Contains(reply, "Je passe te chercher à 18h") {
		t.Fatalf("expected confirmation prompt, got (%v, %q)", handled, reply)
	}

	// Step 3: cancel
	handled, reply = sup.tryHandlePhoneAction(context.Background(), "Annule")
	if !handled || !strings.Contains(reply, "annule") {
		t.Fatalf("expected cancel reply, got (%v, %q)", handled, reply)
	}
	if _, sent := bc.lastPhoneAction(t); sent {
		t.Fatalf("cancelled SMS must not emit PHONE_ACTION")
	}

	// Direct one-shot command with recipient + message
	handled, reply = sup.tryHandlePhoneAction(context.Background(), "Envoie un texto à Alice pour lui dire que je suis devant")
	if !handled || !strings.Contains(reply, "Alice") || !strings.Contains(reply, "Je suis devant") {
		t.Fatalf("expected direct draft prompt, got (%v, %q)", handled, reply)
	}
	handled, reply = sup.tryHandlePhoneAction(context.Background(), "Oui")
	if !handled {
		t.Fatalf("expected confirmation handled")
	}
	act, ok := bc.lastPhoneAction(t)
	if !ok || act.Action != "send_sms" || act.Params["recipient_name"] != "Alice" || act.Params["message"] != "Je suis devant" {
		t.Fatalf("unexpected send_sms action: %+v", act)
	}
}

func TestPhoneWhatsAppIncomingReadAutoReplyAndSend(t *testing.T) {
	sup := &SuperiorAgent{}
	bc := &mockPhoneBroadcaster{}
	sup.SetDeviceBroadcaster(bc)

	// Incoming WhatsApp message
	ann := sup.RecordIncomingWhatsApp("Alice", "Famille", "Tu arrives vers quelle heure ?", "0|com.whatsapp|1|key1", "com.whatsapp", time.Now())
	if !strings.Contains(ann, "WhatsApp") || !strings.Contains(ann, "Alice") || !strings.Contains(ann, "Famille") {
		t.Fatalf("unexpected WhatsApp announcement: %q", ann)
	}

	// Read last WhatsApp
	handled, reply := sup.tryHandlePhoneAction(context.Background(), "Lis mon dernier message WhatsApp")
	if !handled || !strings.Contains(reply, "Alice") || !strings.Contains(reply, "Famille") {
		t.Fatalf("unexpected read WhatsApp reply: (%v, %q)", handled, reply)
	}

	// Generic "Réponds-lui que..." automatically routes to WhatsApp because it was the latest incoming channel!
	handled, reply = sup.tryHandlePhoneAction(context.Background(), "Réponds-lui que j'arrive dans 5 minutes")
	if !handled || !strings.Contains(reply, "sur WhatsApp") || !strings.Contains(reply, "Alice") {
		t.Fatalf("expected WhatsApp confirmation prompt, got (%v, %q)", handled, reply)
	}
	handled, reply = sup.tryHandlePhoneAction(context.Background(), "Oui")
	if !handled || !strings.Contains(reply, "WhatsApp") {
		t.Fatalf("expected WhatsApp send confirmation, got (%v, %q)", handled, reply)
	}
	act, ok := bc.lastPhoneAction(t)
	if !ok || act.Action != "send_whatsapp" || act.Params["notification_key"] != "0|com.whatsapp|1|key1" || act.Params["message"] != "J'arrive dans 5 minutes" {
		t.Fatalf("unexpected send_whatsapp action: %+v", act)
	}

	// New outgoing WhatsApp to a named contact
	handled, reply = sup.tryHandlePhoneAction(context.Background(), "Envoie un WhatsApp à Maëva pour lui dire que je prends le pain")
	if !handled || !strings.Contains(reply, "sur WhatsApp") || !strings.Contains(reply, "Maëva") {
		t.Fatalf("expected new WhatsApp draft prompt, got (%v, %q)", handled, reply)
	}
	handled, _ = sup.tryHandlePhoneAction(context.Background(), "Oui envoie")
	if !handled {
		t.Fatalf("expected confirmation handled")
	}
	act, ok = bc.lastPhoneAction(t)
	if !ok || act.Action != "send_whatsapp" || act.Params["recipient_name"] != "Maëva" || act.Params["message"] != "Je prends le pain" {
		t.Fatalf("unexpected send_whatsapp action: %+v", act)
	}
}
