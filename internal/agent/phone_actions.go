package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
)

// DeviceBroadcaster pushes real-time messages to a specific client device ("android" or "pc").
type DeviceBroadcaster interface {
	BroadcastToDevice(device string, message string)
}

// PhoneAction is the extensible JSON command sent over SSE to the Android companion app
// with the prefix "PHONE_ACTION:".
type PhoneAction struct {
	ID           string            `json:"id"`
	Action       string            `json:"action"` // "navigate", "send_sms", "send_whatsapp", "save_place", ...
	Params       map[string]string `json:"params"`
	Announcement string            `json:"announcement,omitempty"`
}

// IncomingSMS represents an SMS received on the user's Android smartphone.
type IncomingSMS struct {
	SenderName  string    `json:"sender_name"`
	PhoneNumber string    `json:"phone_number"`
	Body        string    `json:"body"`
	Timestamp   time.Time `json:"timestamp"`
}

// IncomingWhatsApp represents a WhatsApp message intercepted via Android NotificationListenerService.
type IncomingWhatsApp struct {
	SenderName      string    `json:"sender_name"`
	GroupName       string    `json:"group_name,omitempty"`
	Body            string    `json:"body"`
	NotificationKey string    `json:"notification_key,omitempty"`
	PackageName     string    `json:"package_name,omitempty"`
	Timestamp       time.Time `json:"timestamp"`
}

// PendingMessageDraft holds an outgoing SMS or WhatsApp message waiting for confirmation or dictation.
type PendingMessageDraft struct {
	Channel         string // "sms" or "whatsapp"
	RecipientName   string
	PhoneNumber     string
	NotificationKey string
	Message         string
	NeedsMessage    bool
	CreatedAt       time.Time
}

// PhoneBridgeState stores recent smartphone messages (SMS & WhatsApp) and pending confirmations.
type PhoneBridgeState struct {
	mu                  sync.RWMutex
	recentSMS           []IncomingSMS
	recentWhatsApp      []IncomingWhatsApp
	lastIncomingChannel string // "sms" or "whatsapp"
	lastIncomingTime    time.Time
	pendingDraft        *PendingMessageDraft
	savedPlaces         map[string]string
}

func newPhoneBridgeState() *PhoneBridgeState {
	return &PhoneBridgeState{
		recentSMS:      make([]IncomingSMS, 0, 15),
		recentWhatsApp: make([]IncomingWhatsApp, 0, 15),
		savedPlaces:    make(map[string]string),
	}
}

// SetDeviceBroadcaster attaches a device-targeted SSE broadcaster (EventHub) to SuperiorAgent.
func (a *SuperiorAgent) SetDeviceBroadcaster(db DeviceBroadcaster) {
	a.deviceBroadcaster = db
}

func (a *SuperiorAgent) ensurePhoneState() *PhoneBridgeState {
	a.phoneStateOnce.Do(func() {
		if a.phoneState == nil {
			a.phoneState = newPhoneBridgeState()
		}
	})
	return a.phoneState
}

// EmitPhoneAction dispatches an extensible PHONE_ACTION command to connected Android clients.
func (a *SuperiorAgent) EmitPhoneAction(action string, params map[string]string, announcement string) bool {
	if a.deviceBroadcaster == nil {
		return false
	}
	payload := PhoneAction{
		ID:           fmt.Sprintf("act_%d", time.Now().UnixNano()),
		Action:       action,
		Params:       params,
		Announcement: announcement,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return false
	}
	a.deviceBroadcaster.BroadcastToDevice("android", "PHONE_ACTION:"+string(raw))
	return true
}

// RecordIncomingSMS stores an incoming smartphone SMS and returns a concise spoken announcement.
func (a *SuperiorAgent) RecordIncomingSMS(senderName, phoneNumber, body string, ts time.Time) string {
	st := a.ensurePhoneState()
	if ts.IsZero() {
		ts = time.Now()
	}
	sender := strings.TrimSpace(senderName)
	number := strings.TrimSpace(phoneNumber)
	msgBody := strings.TrimSpace(body)
	if sender == "" {
		sender = number
	}
	if sender == "" {
		sender = "un inconnu"
	}

	entry := IncomingSMS{
		SenderName:  sender,
		PhoneNumber: number,
		Body:        msgBody,
		Timestamp:   ts,
	}

	st.mu.Lock()
	st.recentSMS = append(st.recentSMS, entry)
	if len(st.recentSMS) > 15 {
		st.recentSMS = st.recentSMS[len(st.recentSMS)-15:]
	}
	st.lastIncomingChannel = "sms"
	st.lastIncomingTime = ts
	st.mu.Unlock()

	spokenBody := msgBody
	if len([]rune(spokenBody)) > 260 {
		spokenBody = string([]rune(spokenBody)[:260]) + "..."
	}
	return fmt.Sprintf("Nouveau SMS de %s : %s. Tu veux que je réponde ?", sender, spokenBody)
}

// RecordIncomingWhatsApp stores an incoming WhatsApp message and returns a concise spoken announcement.
func (a *SuperiorAgent) RecordIncomingWhatsApp(senderName, groupName, body, notificationKey, packageName string, ts time.Time) string {
	st := a.ensurePhoneState()
	if ts.IsZero() {
		ts = time.Now()
	}
	sender := strings.TrimSpace(senderName)
	group := strings.TrimSpace(groupName)
	msgBody := strings.TrimSpace(body)
	if sender == "" {
		sender = "un contact"
	}

	entry := IncomingWhatsApp{
		SenderName:      sender,
		GroupName:       group,
		Body:            msgBody,
		NotificationKey: strings.TrimSpace(notificationKey),
		PackageName:     strings.TrimSpace(packageName),
		Timestamp:       ts,
	}

	st.mu.Lock()
	st.recentWhatsApp = append(st.recentWhatsApp, entry)
	if len(st.recentWhatsApp) > 15 {
		st.recentWhatsApp = st.recentWhatsApp[len(st.recentWhatsApp)-15:]
	}
	st.lastIncomingChannel = "whatsapp"
	st.lastIncomingTime = ts
	st.mu.Unlock()

	spokenBody := msgBody
	if len([]rune(spokenBody)) > 260 {
		spokenBody = string([]rune(spokenBody)[:260]) + "..."
	}
	if group != "" && !strings.EqualFold(group, sender) {
		return fmt.Sprintf("Nouveau message WhatsApp de %s dans %s : %s. Tu veux que je réponde ?", sender, group, spokenBody)
	}
	return fmt.Sprintf("Nouveau message WhatsApp de %s : %s. Tu veux que je réponde ?", sender, spokenBody)
}

// GetLastIncomingSMS returns the most recent SMS received from the smartphone, if any.
func (a *SuperiorAgent) GetLastIncomingSMS() (IncomingSMS, bool) {
	st := a.ensurePhoneState()
	st.mu.RLock()
	defer st.mu.RUnlock()
	if len(st.recentSMS) == 0 {
		return IncomingSMS{}, false
	}
	return st.recentSMS[len(st.recentSMS)-1], true
}

// GetLastIncomingWhatsApp returns the most recent WhatsApp message received from the smartphone, if any.
func (a *SuperiorAgent) GetLastIncomingWhatsApp() (IncomingWhatsApp, bool) {
	st := a.ensurePhoneState()
	st.mu.RLock()
	defer st.mu.RUnlock()
	if len(st.recentWhatsApp) == 0 {
		return IncomingWhatsApp{}, false
	}
	return st.recentWhatsApp[len(st.recentWhatsApp)-1], true
}

func (a *SuperiorAgent) getSavedPlace(alias string) string {
	key := strings.ToLower(strings.TrimSpace(alias))
	st := a.ensurePhoneState()
	st.mu.RLock()
	val := st.savedPlaces[key]
	st.mu.RUnlock()
	if val != "" {
		return val
	}
	if a.coreMemory != nil {
		vol := a.coreMemory.GetProfile().Volatile
		switch key {
		case "maison":
			if v := strings.TrimSpace(vol["Adresse maison"]); v != "" {
				return v
			}
		case "travail":
			if v := strings.TrimSpace(vol["Adresse travail"]); v != "" {
				return v
			}
		}
	}
	return ""
}

func (a *SuperiorAgent) savePlace(alias, address string) {
	key := strings.ToLower(strings.TrimSpace(alias))
	addr := strings.TrimSpace(address)
	if key == "" || addr == "" {
		return
	}
	st := a.ensurePhoneState()
	st.mu.Lock()
	st.savedPlaces[key] = addr
	st.mu.Unlock()

	if a.coreMemory != nil {
		volKey := ""
		switch key {
		case "maison":
			volKey = "Adresse maison"
		case "travail":
			volKey = "Adresse travail"
		}
		if volKey != "" {
			a.coreMemory.UpdateVolatileState(volKey, addr)
		}
	}
	a.EmitPhoneAction("save_place", map[string]string{
		"alias":   key,
		"address": addr,
	}, "")
}

func normalizeFrenchPhoneText(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch r {
		case 'à', 'â', 'ä':
			b.WriteRune('a')
		case 'é', 'è', 'ê', 'ë':
			b.WriteRune('e')
		case 'î', 'ï':
			b.WriteRune('i')
		case 'ô', 'ö':
			b.WriteRune('o')
		case 'ù', 'û', 'ü':
			b.WriteRune('u')
		case 'ç':
			b.WriteRune('c')
		case '\u2019', '\u2018':
			b.WriteRune('\'')
		default:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func cleanDestinationPunctuation(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, ".!?,;:")
	s = strings.TrimSpace(s)
	rePolite := regexp.MustCompile(`(?i)\s*(?:s'il te pla[iî]t|stp|merci|pixel)\s*$`)
	s = rePolite.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

var (
	reSavePlace = regexp.MustCompile(`(?i)^(?:enregistre|sauvegarde|retiens|m[eé]morise|note|d[eé]finis?)\s+(?:que\s+)?(?:mon\s+adresse\s+(?:de\s+|du\s+|de\s+la\s+)?|l'adresse\s+(?:de\s+|du\s+|de\s+la\s+)?)(maison|domicile|chez moi|travail|boulot|bureau)\s*(?:est\s+(?:au|a|à)?|c'est|:|=)?\s*(.+)$`)

	reNavigatePrefix = regexp.MustCompile(`(?i)^(?:(?:pixel|ok|dis|peux-tu|tu peux|est-ce que tu peux|s'il te pla[iî]t)[,\s]+)*(?:conduis[\s\-]?moi|conduit[\s\-]?moi|emm[eè]ne[\s\-]?moi|am[eè]ne[\s\-]?moi|guide[\s\-]?moi|navigue|mets?\s+le\s+gps|lance\s+(?:le\s+gps|le\s+guidage|la\s+navigation|google\s+maps|maps|waze)|ouvre\s+(?:google\s+maps|maps|waze)\s+(?:pour\s+aller|vers|direction)?|itin[eé]raire(?:\s+pour\s+aller)?|direction)\s+(.+)$`)

	reReadSMS      = regexp.MustCompile(`(?i)\b(?:lis|lire|r[eé]p[eè]te|quel\s+est|quels\s+sont|montre|v[eé]rifie|ai-je\s+re[cç]u|j'ai\s+re[cç]u)\b.*\b(?:sms|texto|textos)\b`)
	reReadWhatsApp = regexp.MustCompile(`(?i)\b(?:lis|lire|r[eé]p[eè]te|quel\s+est|quels\s+sont|montre|v[eé]rifie|ai-je\s+re[cç]u|j'ai\s+re[cç]u|qu'est-ce\s+qu)\b.*\b(?:whatsapp|whats\s*app|watsap|watsapp)\b`)

	reReplyWhatsAppExplicit = regexp.MustCompile(`(?i)^(?:(?:pixel|ok|dis)[,\s]+)*(?:r[eé]ponds?(?:[\s\-]?lui)?|r[eé]pondre(?:\s+[aà])?)\s+(?:sur\s+|au\s+(?:message\s+)?)?(?:whatsapp|whats\s*app|watsap|watsapp)\s*(?:pour\s+lui\s+dire\s+(?:que|qu')|que|qu'|:|,|\s)\s*(.+)$`)
	reReplySMSChannelOnly   = regexp.MustCompile(`(?i)^(?:(?:pixel|ok|dis)[,\s]+)*(?:r[eé]ponds?(?:[\s\-]?lui)?|r[eé]pondre(?:\s+[aà])?)\s+(?:au\s+|par\s+)?(?:sms|texto)\s*(?:pour\s+lui\s+dire\s+(?:que|qu')|que|qu'|:|,|\s)\s*(.+)$`)
	reReplyGeneric          = regexp.MustCompile(`(?i)^(?:(?:pixel|ok|dis)[,\s]+)*(?:r[eé]ponds?(?:[\s\-]?lui)?|r[eé]pondre(?:\s+[aà])?)(?:\s+au\s+message)?\s*(?:pour\s+lui\s+dire\s+(?:que|qu')|que|qu'|:|,|\s)\s*(.+)$`)

	reReplyLoose = regexp.MustCompile(`(?i)^(?:(?:pixel|ok|dis)[,\s]+)*dis[\s\-]?lui(?:\s+(?:par|sur)\s+(sms|texto|whatsapp|whats\s*app|watsap|watsapp))?\s*(?:que|qu'|:|,|\s)\s*(.+)$`)

	reSendWhatsAppWithMsg = regexp.MustCompile(`(?i)^(?:(?:pixel|ok|dis|peux-tu|tu peux)[,\s]+)*(?:envoie|envoyer|[eé]cris|[eé]crire)\s+(?:(?:un\s+)?(?:message\s+)?(?:whatsapp|whats\s*app|watsap|watsapp)|(?:un\s+message\s+)?sur\s+(?:whatsapp|whats\s*app|watsap|watsapp))\s+(?:[aà]|au|pour)\s+([^:,\n]+?)\s*(?:pour\s+(?:lui\s+)?dire\s+(?:que|qu')|disant\s+(?:que|qu')|avec\s+le\s+message|:\s*|,\s*|\s+que\s+|\s+qu')\s*(.+)$`)

	reSendWhatsAppRecipientOnly = regexp.MustCompile(`(?i)^(?:(?:pixel|ok|dis|peux-tu|tu peux)[,\s]+)*(?:envoie|envoyer|[eé]cris|[eé]crire)\s+(?:(?:un\s+)?(?:message\s+)?(?:whatsapp|whats\s*app|watsap|watsapp)|(?:un\s+message\s+)?sur\s+(?:whatsapp|whats\s*app|watsap|watsapp))\s+(?:[aà]|au|pour)\s+(.+)$`)

	reSendSMSWithMsg = regexp.MustCompile(`(?i)^(?:(?:pixel|ok|dis|peux-tu|tu peux)[,\s]+)*(?:envoie|envoyer|[eé]cris|[eé]crire)\s+(?:un\s+)?(?:sms|texto|message\s+sms)\s+(?:[aà]|au|pour)\s+([^:,\n]+?)\s*(?:pour\s+(?:lui\s+)?dire\s+(?:que|qu')|disant\s+(?:que|qu')|avec\s+le\s+message|:\s*|,\s*|\s+que\s+|\s+qu')\s*(.+)$`)

	reSendSMSRecipientOnly = regexp.MustCompile(`(?i)^(?:(?:pixel|ok|dis|peux-tu|tu peux)[,\s]+)*(?:envoie|envoyer|[eé]cris|[eé]crire)\s+(?:un\s+)?(?:sms|texto|message\s+sms)\s+(?:[aà]|au|pour)\s+(.+)$`)

	reModifyMsgDraft = regexp.MustCompile(`(?i)^(?:non\s*,?\s*)?(?:modifie|change(?:\s+le\s+message)?|corrige|remplace|dis\s+plut[oô]t|[eé]cris\s+plut[oô]t|mets?\s+plut[oô]t|plut[oô]t)\s*(?:par|que|qu'|:|,)?\s*(.+)$`)

	rePhoneDigits = regexp.MustCompile(`^\+?[0-9][0-9\s\.\-]{6,}$`)
)

func detectSavePlaceIntent(input string) (alias string, address string, ok bool) {
	m := reSavePlace.FindStringSubmatch(strings.TrimSpace(input))
	if len(m) < 3 {
		return "", "", false
	}
	rawAlias := normalizeFrenchPhoneText(m[1])
	switch rawAlias {
	case "maison", "domicile", "chez moi":
		alias = "maison"
	case "travail", "boulot", "bureau":
		alias = "travail"
	default:
		return "", "", false
	}
	addr := cleanDestinationPunctuation(m[2])
	if addr == "" {
		return "", "", false
	}
	return alias, addr, true
}

func detectPhoneNavigateIntent(input string) (destination string, alias string, mode string, ok bool) {
	trimmed := strings.TrimSpace(input)
	m := reNavigatePrefix.FindStringSubmatch(trimmed)
	if len(m) < 2 {
		return "", "", "", false
	}

	rawDest := cleanDestinationPunctuation(m[1])
	mode = "d" // driving by default

	normDest := normalizeFrenchPhoneText(rawDest)
	if strings.Contains(normDest, "a pied") || strings.Contains(normDest, "en marchant") {
		mode = "w"
		rawDest = regexp.MustCompile(`(?i)\s*(?:[aà]\s+pied|en\s+marchant)\s*`).ReplaceAllString(rawDest, " ")
	} else if strings.Contains(normDest, "a velo") || strings.Contains(normDest, "en velo") {
		mode = "b"
		rawDest = regexp.MustCompile(`(?i)\s*(?:[aà]\s+v[eé]lo|en\s+v[eé]lo)\s*`).ReplaceAllString(rawDest, " ")
	} else if strings.Contains(normDest, "en voiture") {
		mode = "d"
		rawDest = regexp.MustCompile(`(?i)\s*en\s+voiture\s*`).ReplaceAllString(rawDest, " ")
	}

	rawDest = strings.TrimSpace(rawDest)
	leadPrep := regexp.MustCompile(`(?i)^(?:pour\s+aller\s+)?(?:(?:jusqu'[aà]|vers|direction|pour)\s+(?:la\s+|le\s+|l'|les\s+)?|[aà]\s+la\s+|[aà]\s+l'|[aà]\s+|au\s+|aux\s+)`)
	normBeforeStrip := normalizeFrenchPhoneText(rawDest)

	switch {
	case normBeforeStrip == "maison" || normBeforeStrip == "a la maison" || normBeforeStrip == "la maison" ||
		normBeforeStrip == "chez moi" || normBeforeStrip == "vers la maison" || normBeforeStrip == "a mon domicile" || normBeforeStrip == "domicile":
		return "maison", "maison", mode, true
	case normBeforeStrip == "travail" || normBeforeStrip == "au travail" || normBeforeStrip == "le travail" ||
		normBeforeStrip == "au boulot" || normBeforeStrip == "boulot" || normBeforeStrip == "au bureau" || normBeforeStrip == "bureau" ||
		normBeforeStrip == "vers le travail" || normBeforeStrip == "a mon travail":
		return "travail", "travail", mode, true
	}

	cleaned := strings.TrimSpace(leadPrep.ReplaceAllString(rawDest, ""))
	if cleaned == "" {
		cleaned = rawDest
	}
	cleaned = cleanDestinationPunctuation(cleaned)
	if cleaned == "" {
		return "", "", "", false
	}

	normClean := normalizeFrenchPhoneText(cleaned)
	if normClean == "maison" || normClean == "chez moi" || normClean == "domicile" {
		return "maison", "maison", mode, true
	}
	if normClean == "travail" || normClean == "boulot" || normClean == "bureau" {
		return "travail", "travail", mode, true
	}

	return cleaned, "", mode, true
}

func isDirectSendRequested(input string) (clean string, direct bool) {
	reDirect := regexp.MustCompile(`(?i)\s*(?:sans\s+confirmation|envoie\s+directement|tout\s+de\s+suite)\s*`)
	if reDirect.MatchString(input) {
		return strings.TrimSpace(reDirect.ReplaceAllString(input, " ")), true
	}
	return input, false
}

func isShortAffirmation(norm string) bool {
	aff := []string{
		"oui", "ouais", "ouep", "ok", "okay", "d'accord", "d accord", "vas-y", "vas y",
		"envoie", "envoie-le", "envoie le", "envoyer", "confirme", "je confirme",
		"oui envoie", "oui envoie-le", "oui vas-y", "oui vas y", "c'est bon", "c est bon",
		"parfait", "go", "allez", "oui pixel",
	}
	for _, a := range aff {
		if norm == a {
			return true
		}
	}
	return false
}

func isShortCancellation(norm string) bool {
	cancels := []string{
		"non", "nan", "nop", "annule", "annuler", "laisse tomber", "stop",
		"n'envoie pas", "n envoie pas", "ne l'envoie pas", "pas maintenant", "oublie", "non merci",
	}
	for _, c := range cancels {
		if norm == c {
			return true
		}
	}
	return false
}

func cleanMessageBody(msg string) string {
	msg = strings.TrimSpace(msg)
	msg = strings.Trim(msg, "\"«»'")
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return ""
	}
	runes := []rune(msg)
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

func channelLabel(ch string) string {
	if ch == "whatsapp" {
		return "sur WhatsApp"
	}
	return "par SMS"
}

func (a *SuperiorAgent) tryHandlePhoneAction(ctx context.Context, input string) (bool, string) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return false, ""
	}
	st := a.ensurePhoneState()
	norm := normalizeFrenchPhoneText(strings.TrimRight(trimmed, ".!?,;:"))

	// 1. Gestion d'un brouillon SMS ou WhatsApp en attente de confirmation ou de dictée (valide 3 min)
	st.mu.Lock()
	draft := st.pendingDraft
	if draft != nil && time.Since(draft.CreatedAt) > 3*time.Minute {
		st.pendingDraft = nil
		draft = nil
	}
	st.mu.Unlock()

	if draft != nil {
		if isShortCancellation(norm) {
			ch := draft.Channel
			st.mu.Lock()
			st.pendingDraft = nil
			st.mu.Unlock()
			if ch == "whatsapp" {
				return true, "D'accord, j'annule le message WhatsApp."
			}
			return true, "D'accord, j'annule le SMS."
		}

		if draft.NeedsMessage {
			msg := cleanMessageBody(trimmed)
			if msg != "" {
				st.mu.Lock()
				if st.pendingDraft != nil {
					st.pendingDraft.Message = msg
					st.pendingDraft.NeedsMessage = false
					st.pendingDraft.CreatedAt = time.Now()
					draft = st.pendingDraft
				}
				st.mu.Unlock()
				targetLabel := draft.RecipientName
				if targetLabel == "" {
					targetLabel = draft.PhoneNumber
				}
				return true, fmt.Sprintf("Je vais envoyer %s à %s : « %s ». Je l'envoie ?", channelLabel(draft.Channel), targetLabel, draft.Message)
			}
		}

		if isShortAffirmation(norm) {
			st.mu.Lock()
			finalDraft := st.pendingDraft
			st.pendingDraft = nil
			st.mu.Unlock()
			if finalDraft != nil {
				return true, a.dispatchOutgoingMessage(*finalDraft)
			}
		}

		if m := reModifyMsgDraft.FindStringSubmatch(trimmed); len(m) >= 2 {
			newMsg := cleanMessageBody(m[1])
			if newMsg != "" {
				st.mu.Lock()
				if st.pendingDraft != nil {
					st.pendingDraft.Message = newMsg
					st.pendingDraft.CreatedAt = time.Now()
					draft = st.pendingDraft
				}
				st.mu.Unlock()
				targetLabel := draft.RecipientName
				if targetLabel == "" {
					targetLabel = draft.PhoneNumber
				}
				return true, fmt.Sprintf("D'accord, nouveau message %s pour %s : « %s ». Je l'envoie ?", channelLabel(draft.Channel), targetLabel, draft.Message)
			}
		}
	}

	// 2. Enregistrement d'une adresse favorite (maison / travail)
	if alias, address, ok := detectSavePlaceIntent(trimmed); ok {
		a.savePlace(alias, address)
		return true, fmt.Sprintf("C'est noté, j'ai enregistré ton adresse %s : %s.", alias, address)
	}

	// 3. Navigation GPS (Google Maps / Waze sur Android)
	if dest, alias, mode, ok := detectPhoneNavigateIntent(trimmed); ok {
		resolvedDest := dest
		if alias != "" {
			if saved := a.getSavedPlace(alias); saved != "" {
				resolvedDest = saved
			}
		}
		params := map[string]string{
			"destination": resolvedDest,
			"alias":       alias,
			"mode":        mode,
		}
		sent := a.EmitPhoneAction("navigate", params, "")
		displayDest := dest
		if alias != "" && resolvedDest != alias {
			displayDest = fmt.Sprintf("%s (%s)", alias, resolvedDest)
		}
		modeLabel := ""
		if mode == "w" {
			modeLabel = " à pied"
		} else if mode == "b" {
			modeLabel = " à vélo"
		}
		if !sent {
			return true, fmt.Sprintf("Je lance le guidage%s vers %s dans Maps (connecte le smartphone pour exécuter l'action).", modeLabel, displayDest)
		}
		return true, fmt.Sprintf("Je lance le guidage%s vers %s dans Maps.", modeLabel, displayDest)
	}

	// 4a. Lecture des messages WhatsApp reçus
	if reReadWhatsApp.MatchString(trimmed) {
		st.mu.RLock()
		count := len(st.recentWhatsApp)
		var list []IncomingWhatsApp
		if count > 0 {
			list = append([]IncomingWhatsApp(nil), st.recentWhatsApp...)
		}
		st.mu.RUnlock()

		if count == 0 {
			return true, "Je n'ai reçu aucun message WhatsApp récent depuis ton téléphone."
		}
		wantsMultiple := strings.Contains(norm, "mes whatsapp") || strings.Contains(norm, "mes messages") || strings.Contains(norm, "derniers")
		if !wantsMultiple || count == 1 {
			last := list[count-1]
			if last.GroupName != "" && !strings.EqualFold(last.GroupName, last.SenderName) {
				return true, fmt.Sprintf("Dernier message WhatsApp de %s dans %s : « %s ». Tu veux que je réponde ?", last.SenderName, last.GroupName, last.Body)
			}
			return true, fmt.Sprintf("Dernier message WhatsApp de %s : « %s ». Tu veux que je réponde ?", last.SenderName, last.Body)
		}
		start := count - 3
		if start < 0 {
			start = 0
		}
		var sb strings.Builder
		sb.WriteString("Voici tes derniers messages WhatsApp : ")
		for i := count - 1; i >= start; i-- {
			w := list[i]
			sb.WriteString(fmt.Sprintf("%s a écrit : « %s ». ", w.SenderName, w.Body))
		}
		return true, strings.TrimSpace(sb.String())
	}

	// 4b. Lecture des SMS reçus
	if reReadSMS.MatchString(trimmed) {
		st.mu.RLock()
		count := len(st.recentSMS)
		var list []IncomingSMS
		if count > 0 {
			list = append([]IncomingSMS(nil), st.recentSMS...)
		}
		st.mu.RUnlock()

		if count == 0 {
			return true, "Je n'ai reçu aucun SMS récent depuis ton téléphone."
		}
		wantsMultiple := strings.Contains(norm, "mes sms") || strings.Contains(norm, "mes textos") || strings.Contains(norm, "derniers")
		if !wantsMultiple || count == 1 {
			last := list[count-1]
			return true, fmt.Sprintf("Dernier SMS de %s : « %s ». Tu veux que je réponde ?", last.SenderName, last.Body)
		}
		start := count - 3
		if start < 0 {
			start = 0
		}
		var sb strings.Builder
		sb.WriteString("Voici tes derniers SMS : ")
		for i := count - 1; i >= start; i-- {
			s := list[i]
			sb.WriteString(fmt.Sprintf("%s a écrit : « %s ». ", s.SenderName, s.Body))
		}
		return true, strings.TrimSpace(sb.String())
	}

	// 5. Réponses au dernier message reçu (WhatsApp explicite, SMS explicite, ou canal automatique du dernier message reçu !)
	cleanInput, directSend := isDirectSendRequested(trimmed)

	if m := reReplyWhatsAppExplicit.FindStringSubmatch(cleanInput); len(m) >= 2 {
		last, hasLast := a.GetLastIncomingWhatsApp()
		if !hasLast {
			return true, "Je n'ai aucun message WhatsApp récent auquel répondre. Dis-moi à qui tu veux écrire sur WhatsApp."
		}
		msg := cleanMessageBody(m[1])
		return true, a.stageOrSendMessage(PendingMessageDraft{
			Channel:         "whatsapp",
			RecipientName:   last.SenderName,
			NotificationKey: last.NotificationKey,
			Message:         msg,
		}, directSend)
	}

	if m := reReplySMSChannelOnly.FindStringSubmatch(cleanInput); len(m) >= 2 {
		last, hasLast := a.GetLastIncomingSMS()
		if !hasLast {
			return true, "Je n'ai aucun SMS récent auquel répondre. Dis-moi à qui tu veux envoyer le SMS."
		}
		msg := cleanMessageBody(m[1])
		return true, a.stageOrSendMessage(PendingMessageDraft{
			Channel:       "sms",
			RecipientName: last.SenderName,
			PhoneNumber:   last.PhoneNumber,
			Message:       msg,
		}, directSend)
	}

	if m := reReplyGeneric.FindStringSubmatch(cleanInput); len(m) >= 2 {
		msg := cleanMessageBody(m[1])
		return true, a.replyToLastIncoming(msg, directSend)
	}

	// "Dis-lui que..." seulement si un SMS ou WhatsApp vient d'arriver dans les 10 dernières minutes (ou canal explicitement précisé)
	if m := reReplyLoose.FindStringSubmatch(cleanInput); len(m) >= 3 {
		explicitChan := strings.ToLower(strings.TrimSpace(m[1]))
		msg := cleanMessageBody(m[2])
		if strings.Contains(explicitChan, "what") || strings.Contains(explicitChan, "wats") {
			if last, ok := a.GetLastIncomingWhatsApp(); ok {
				return true, a.stageOrSendMessage(PendingMessageDraft{
					Channel:         "whatsapp",
					RecipientName:   last.SenderName,
					NotificationKey: last.NotificationKey,
					Message:         msg,
				}, directSend)
			}
			return true, "Je n'ai aucun message WhatsApp récent auquel répondre."
		}
		if explicitChan == "sms" || explicitChan == "texto" {
			if last, ok := a.GetLastIncomingSMS(); ok {
				return true, a.stageOrSendMessage(PendingMessageDraft{
					Channel:       "sms",
					RecipientName: last.SenderName,
					PhoneNumber:   last.PhoneNumber,
					Message:       msg,
				}, directSend)
			}
			return true, "Je n'ai aucun SMS récent auquel répondre."
		}
		st.mu.RLock()
		lastTime := st.lastIncomingTime
		st.mu.RUnlock()
		if !lastTime.IsZero() && time.Since(lastTime) <= 10*time.Minute {
			return true, a.replyToLastIncoming(msg, directSend)
		}
	}

	// 6a. Envoi d'un nouveau message WhatsApp à un contact ou numéro
	if m := reSendWhatsAppWithMsg.FindStringSubmatch(cleanInput); len(m) >= 3 {
		recipient := cleanDestinationPunctuation(m[1])
		msg := cleanMessageBody(m[2])
		if recipient != "" && msg != "" {
			name, phone := splitRecipientNameOrPhone(recipient)
			return true, a.stageOrSendMessage(PendingMessageDraft{
				Channel:       "whatsapp",
				RecipientName: name,
				PhoneNumber:   phone,
				Message:       msg,
			}, directSend)
		}
	}

	if m := reSendWhatsAppRecipientOnly.FindStringSubmatch(cleanInput); len(m) >= 2 {
		recipient := cleanDestinationPunctuation(m[1])
		if recipient != "" {
			name, phone := splitRecipientNameOrPhone(recipient)
			st.mu.Lock()
			st.pendingDraft = &PendingMessageDraft{
				Channel:       "whatsapp",
				RecipientName: name,
				PhoneNumber:   phone,
				NeedsMessage:  true,
				CreatedAt:     time.Now(),
			}
			st.mu.Unlock()
			label := name
			if label == "" {
				label = phone
			}
			return true, fmt.Sprintf("Quel message WhatsApp veux-tu envoyer à %s ?", label)
		}
	}

	// 6b. Envoi d'un nouveau SMS à un contact ou numéro
	if m := reSendSMSWithMsg.FindStringSubmatch(cleanInput); len(m) >= 3 {
		recipient := cleanDestinationPunctuation(m[1])
		msg := cleanMessageBody(m[2])
		if recipient != "" && msg != "" {
			name, phone := splitRecipientNameOrPhone(recipient)
			return true, a.stageOrSendMessage(PendingMessageDraft{
				Channel:       "sms",
				RecipientName: name,
				PhoneNumber:   phone,
				Message:       msg,
			}, directSend)
		}
	}

	if m := reSendSMSRecipientOnly.FindStringSubmatch(cleanInput); len(m) >= 2 {
		recipient := cleanDestinationPunctuation(m[1])
		if recipient != "" {
			name, phone := splitRecipientNameOrPhone(recipient)
			st.mu.Lock()
			st.pendingDraft = &PendingMessageDraft{
				Channel:       "sms",
				RecipientName: name,
				PhoneNumber:   phone,
				NeedsMessage:  true,
				CreatedAt:     time.Now(),
			}
			st.mu.Unlock()
			label := name
			if label == "" {
				label = phone
			}
			return true, fmt.Sprintf("Quel message veux-tu envoyer par SMS à %s ?", label)
		}
	}

	return false, ""
}

func (a *SuperiorAgent) replyToLastIncoming(msg string, directSend bool) string {
	st := a.ensurePhoneState()
	st.mu.RLock()
	lastChan := st.lastIncomingChannel
	st.mu.RUnlock()

	if lastChan == "whatsapp" {
		if last, ok := a.GetLastIncomingWhatsApp(); ok {
			return a.stageOrSendMessage(PendingMessageDraft{
				Channel:         "whatsapp",
				RecipientName:   last.SenderName,
				NotificationKey: last.NotificationKey,
				Message:         msg,
			}, directSend)
		}
	}
	if last, ok := a.GetLastIncomingSMS(); ok {
		return a.stageOrSendMessage(PendingMessageDraft{
			Channel:       "sms",
			RecipientName: last.SenderName,
			PhoneNumber:   last.PhoneNumber,
			Message:       msg,
		}, directSend)
	}
	if last, ok := a.GetLastIncomingWhatsApp(); ok {
		return a.stageOrSendMessage(PendingMessageDraft{
			Channel:         "whatsapp",
			RecipientName:   last.SenderName,
			NotificationKey: last.NotificationKey,
			Message:         msg,
		}, directSend)
	}
	return "Je n'ai aucun SMS ni message WhatsApp récent auquel répondre. Dis-moi à qui tu veux écrire."
}

func splitRecipientNameOrPhone(raw string) (name string, phone string) {
	cleaned := strings.TrimSpace(raw)
	if rePhoneDigits.MatchString(cleaned) {
		compact := strings.Map(func(r rune) rune {
			if (r >= '0' && r <= '9') || r == '+' {
				return r
			}
			return -1
		}, cleaned)
		return "", compact
	}
	return cleaned, ""
}

func (a *SuperiorAgent) stageOrSendMessage(draft PendingMessageDraft, directSend bool) string {
	if draft.Channel == "" {
		draft.Channel = "sms"
	}
	draft.RecipientName = strings.TrimSpace(draft.RecipientName)
	draft.PhoneNumber = strings.TrimSpace(draft.PhoneNumber)
	draft.NotificationKey = strings.TrimSpace(draft.NotificationKey)
	draft.Message = strings.TrimSpace(draft.Message)
	draft.CreatedAt = time.Now()

	if directSend {
		return a.dispatchOutgoingMessage(draft)
	}
	st := a.ensurePhoneState()
	st.mu.Lock()
	st.pendingDraft = &draft
	st.mu.Unlock()

	label := draft.RecipientName
	if label == "" {
		label = draft.PhoneNumber
	}
	return fmt.Sprintf("Je vais envoyer %s à %s : « %s ». Je l'envoie ?", channelLabel(draft.Channel), label, draft.Message)
}

func (a *SuperiorAgent) dispatchOutgoingMessage(draft PendingMessageDraft) string {
	label := draft.RecipientName
	if label == "" {
		label = draft.PhoneNumber
	}

	if draft.Channel == "whatsapp" {
		sent := a.EmitPhoneAction("send_whatsapp", map[string]string{
			"recipient_name":   draft.RecipientName,
			"phone_number":     draft.PhoneNumber,
			"notification_key": draft.NotificationKey,
			"message":          draft.Message,
		}, "")
		if !sent {
			return fmt.Sprintf("Message WhatsApp prêt pour %s, mais le téléphone n'est pas connecté.", label)
		}
		return fmt.Sprintf("C'est parti, j'envoie le message WhatsApp à %s.", label)
	}

	sent := a.EmitPhoneAction("send_sms", map[string]string{
		"recipient_name": draft.RecipientName,
		"phone_number":   draft.PhoneNumber,
		"message":        draft.Message,
	}, "")
	if !sent {
		return fmt.Sprintf("SMS prêt pour %s, mais le téléphone n'est pas connecté.", label)
	}
	return fmt.Sprintf("C'est parti, j'envoie le SMS à %s.", label)
}
