import sys
import os
import re
import json
from datetime import datetime

CONFIG_DIR = os.path.join(os.path.expanduser("~"), ".pixel", "skills")
CONFIG_FILE = os.path.join(CONFIG_DIR, "bedtime_reminder.json")

DEFAULT_THRESHOLD = (19, 0)

ADVICES = {
    0: [
        "Commence a te preparer doucement : evite les taches qui prendront 1 heure.",
        "Eteins les ecrans vains et va te preparer au coucher.",
        "Une petite balade ou une douche tieide t'aidera a decompresser."
    ],
    1: [
        "C'est tard : evite les series epiques, ce soir c'est plus un episode.",
        "Range ton espace de travail, ton sommeil te dira merci.",
        "Bouche fermee, telephone en mode avion : c'est le moment."
    ],
    2: [
        "Vraiment tard. Une seule tache restante ? Fais-la et arrete-toi la.",
        "Couche-toi maintenant, meme imparfaitement. Le perfectionnisme peut attendre demain.",
        "Lumiere tamisee, pas de cafeine, pas de scroll : direction le lit."
    ],
    3: [
        "Il est TRES tard. Arrete tout, eteins, et va dormir.",
        "Dernier appel : le lit t'attend. Reveil demain matin = pas de negociation.",
        "Nuit blanche evitee de justesse : au lit, maintenant."
    ],
    4: [
        "Tu es encore debout en pleine nuit. C'est l'heure absolue de dormir.",
        "Nuit profonde : chaque minute compte. Eteins tout et repose-toi."
    ]
}


def get_now():
    fake = os.environ.get("PIXEL_NOW")
    if fake:
        try:
            return datetime.strptime(fake.strip(), "%Y-%m-%d %H:%M")
        except Exception:
            pass
    return datetime.now()


def load_config():
    try:
        with open(CONFIG_FILE, "r", encoding="utf-8") as f:
            data = json.load(f)
        if isinstance(data, dict):
            return data
    except Exception:
        pass
    return {}


def save_config(cfg):
    try:
        os.makedirs(CONFIG_DIR, exist_ok=True)
        with open(CONFIG_FILE, "w", encoding="utf-8") as f:
            json.dump(cfg, f, ensure_ascii=False, indent=2)
        return True
    except Exception:
        return False


def parse_time(query):
    """Extrait une heure (h, m) depuis la requete. Retourne None si absente."""
    q = (query or "").lower()
    if "minuit" in q:
        return (0, 0)
    if re.search(r"\bmidi\b", q):
        return (12, 0)
    m = re.search(r"(\d{1,2})\s*(?:h|heures?|:)?\s*(\d{1,2})?\s*(?:min|minutes?)?", q)
    if m:
        raw = m.group(0)
        if not re.search(r"(h|:|heure|min)", raw):
            return None
        h = int(m.group(1))
        mi = int(m.group(2)) if m.group(2) else 0
        if 0 <= h <= 23 and 0 <= mi <= 59:
            return (h, mi)
    return None


def severity(minutes_now, threshold):
    thr = threshold[0] * 60 + threshold[1]
    if minutes_now < 5 * 60:
        return 4
    diff = minutes_now - thr
    if diff < 0:
        return -1
    if diff < 60:
        return 0
    if diff < 120:
        return 1
    if diff < 240:
        return 2
    return 3


def fmt_delta(minutes):
    minutes = abs(int(minutes))
    h, m = divmod(minutes, 60)
    parts = []
    if h:
        parts.append("%dh" % h)
    if m:
        parts.append("%dmin" % m)
    return " ".join(parts) if parts else "0min"


def pick_advice(sev):
    pool = ADVICES.get(sev)
    if not pool:
        return ""
    return pool[int(datetime.now().timestamp()) % len(pool)]


def main():
    try:
        query = sys.argv[1] if len(sys.argv) > 1 else ""
        query = (query or "").strip()
        q = query.lower()

        cfg = load_config()

        # --- Desactivation / reactivation ---
        if re.search(r"\b(desactive|desactiver|stop|arrete|supprime|pause)\b", q) and not parse_time(query):
            cfg["enabled"] = False
            save_config(cfg)
            print("Rappel de coucher DESACTIVE.")
            print("Dis-moi « reactive le rappel du soir » pour le rallumer.")
            return

        if re.search(r"\b(active|reactive|remets|resume|rouvre)\b", q) and not parse_time(query):
            cfg["enabled"] = True
            save_config(cfg)
            thr = cfg.get("threshold", list(DEFAULT_THRESHOLD))
            try:
                print("Rappel de coucher REACTIVE (seuil %02d:%02d)." % (int(thr[0]), int(thr[1])))
            except Exception:
                print("Rappel de coucher REACTIVE.")
            return

        # --- Seuil ---
        parsed = parse_time(query)
        memorize = bool(re.search(
            r"\b(memorise|memoriser|sauvegarde|sauvegarder|definit|definir|definis|set|nouveau|change|modifie)\b",
            q))

        if parsed and memorize:
            cfg["threshold"] = [parsed[0], parsed[1]]
            cfg["enabled"] = True
            ok = save_config(cfg)
            msg = "Seuil de coucher memorise : %02d:%02d." % (parsed[0], parsed[1])
            if not ok:
                msg += " (memoire non persistee, utilise pour cette fois)."
            print(msg)
            return

        if parsed:
            threshold = parsed
            source = "indiquee dans ta requete"
        else:
            thr = cfg.get("threshold", list(DEFAULT_THRESHOLD))
            try:
                threshold = (int(thr[0]), int(thr[1]))
            except Exception:
                threshold = DEFAULT_THRESHOLD
            source = "parametre enregistre" if "threshold" in cfg else "par defaut (19:00)"

        if not cfg.get("enabled", True):
            print("Le rappel de coucher est desactive (seuil %02d:%02d)." % (threshold[0], threshold[1]))
            print("Dis « reactive le rappel du soir » pour le rallumer.")
            return

        now = get_now()
        minutes_now = now.hour * 60 + now.minute
        thr_minutes = threshold[0] * 60 + threshold[1]
        sev = severity(minutes_now, threshold)
        clock = now.strftime("%H:%M")
        day = now.strftime("%A %d/%m/%Y").capitalize()

        header = "Rappel du coucher - %s, il est %s" % (day, clock)
        line_thr = "Seuil : %02d:%02d (%s)" % (threshold[0], threshold[1], source)

        if sev == -1:
            reste = thr_minutes - minutes_now
            target = now.replace(hour=threshold[0], minute=threshold[1], second=0, microsecond=0)
            print(header)
            print(line_thr)
            print("OK : pas encore l'heure de t'inquieter, tout est dans l'ordre pour l'instant.")
            print("Il reste %s avant le rappel de %s." % (fmt_delta(reste), target.strftime("%H:%M")))
            print("Conseil : profites-en pour avancer, on revoit ca plus tard.")
        else:
            depasse = minutes_now - thr_minutes
            print(header)
            print(line_thr)
            print("ALERTE : tu es en retard de %s sur ton heure de coucher." % fmt_delta(depasse))
            print("Conseil : " + pick_advice(sev))
            if sev >= 3:
                print("Action immediate : eteins les ecrans et va te coucher des maintenant.")
            elif sev >= 1:
                print("Action : termine ce que tu fais et arrete-toi, le lit t'attend.")
            else:
                print("Action : previens-toi que ca va vite passer, previse ta soiree.")

    except Exception as e:
        print("Erreur : %s" % e)


if __name__ == "__main__":
    main()