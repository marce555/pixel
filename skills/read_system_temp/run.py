#!/usr/bin/env python3
import glob
import json
import os
import subprocess
import sys


def read_from_sensors():
    """Lit les températures réelles via `sensors -j` (lm_sensors)."""
    try:
        res = subprocess.run(
            ["sensors", "-j"],
            capture_output=True,
            text=True,
            timeout=5,
        )
        if res.returncode != 0 or not res.stdout.strip():
            return None
        data = json.loads(res.stdout)
    except Exception:
        return None

    readings = []
    for chip, features in data.items():
        if not isinstance(features, dict):
            continue
        for label, values in features.items():
            if not isinstance(values, dict):
                continue
            for key, val in values.items():
                if key.endswith("_input") and "temp" in key and isinstance(val, (int, float)):
                    # Filtre les valeurs manifestement aberrantes
                    if -20.0 <= val <= 130.0:
                        readings.append((chip, label, round(float(val), 1)))
    return readings


def read_from_sysfs():
    """Fallback sans dépendance externe via /sys/class/hwmon."""
    readings = []
    for hwmon in sorted(glob.glob("/sys/class/hwmon/hwmon*")):
        name_path = os.path.join(hwmon, "name")
        chip = "hwmon"
        if os.path.exists(name_path):
            try:
                chip = open(name_path).read().strip()
            except Exception:
                pass
        for temp_file in sorted(glob.glob(os.path.join(hwmon, "temp*_input"))):
            try:
                raw = int(open(temp_file).read().strip())
                val = round(raw / 1000.0, 1)
                if not (-20.0 <= val <= 130.0):
                    continue
                label_file = temp_file.replace("_input", "_label")
                label = os.path.basename(temp_file).replace("_input", "")
                if os.path.exists(label_file):
                    label = open(label_file).read().strip() or label
                readings.append((chip, label, val))
            except Exception:
                continue
    return readings


def main():
    try:
        query = sys.argv[1].lower() if len(sys.argv) > 1 else ""
        readings = read_from_sensors()
        if not readings:
            readings = read_from_sysfs()

        if not readings:
            print("Aucun capteur de température lisible trouvé sur le système.")
            return

        # Filtrage léger si la requête cible un composant précis
        if any(k in query for k in ("cpu", "processeur", "ryzen", "core")):
            filtered = [r for r in readings if any(c in r[0].lower() or c in r[1].lower() for c in ("k10temp", "coretemp", "tctl", "tdie", "cpu", "package"))]
            if filtered:
                readings = filtered
        elif any(k in query for k in ("nvme", "ssd", "disque", "disk")):
            filtered = [r for r in readings if "nvme" in r[0].lower() or "drivetemp" in r[0].lower()]
            if filtered:
                readings = filtered
        elif any(k in query for k in ("gpu", "carte graphique", "radeon", "amdgpu")):
            filtered = [r for r in readings if any(c in r[0].lower() for c in ("amdgpu", "nouveau", "nvidia", "radeon"))]
            if filtered:
                readings = filtered

        print("Températures système actuelles :")
        for chip, label, val in readings:
            print(f"- {chip} / {label} : {val:.1f} °C")
    except Exception as e:
        print(f"Erreur lecture températures : {e}")


if __name__ == "__main__":
    main()
