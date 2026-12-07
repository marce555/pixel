#!/usr/bin/env python3
# -*- coding: utf-8 -*-

import os
import sys
import time
import math
import wave
import shutil
from datetime import datetime
import json
import struct
import tempfile
import subprocess
import requests
import re
import urllib.request
import glob
import socket
from PyQt6.QtWidgets import (QApplication, QMainWindow, QWidget, QVBoxLayout, 
                             QHBoxLayout, QLabel, QTextBrowser, QLineEdit, 
                             QPushButton, QTabWidget, QTextEdit, QComboBox, 
                             QSlider, QCheckBox, QSystemTrayIcon, QMenu, QSplitter,
                             QScrollArea, QFrame, QSizePolicy, QMessageBox)
from PyQt6.QtCore import QThread, pyqtSignal, QTimer, Qt, QUrl, QFile, QIODevice
from PyQt6.QtGui import QIcon, QAction, QTextCursor, QFont, QColor, QDesktopServices
from PyQt6.QtMultimedia import (QAudioSource, QAudioFormat, QMediaDevices, QMediaPlayer, 
                                QAudioOutput, QSoundEffect)

class LLMRouterActionWorker(QThread):
    finished = pyqtSignal(bool, dict, str)

    def __init__(self, endpoint, payload, timeout=150):
        super().__init__()
        self.endpoint = endpoint
        self.payload = payload
        self.timeout = timeout

    def run(self):
        try:
            r = requests.post(f"{API_BASE}{self.endpoint}", json=self.payload, timeout=self.timeout)
            try:
                data = r.json()
            except Exception:
                data = {"error": r.text}
            if r.status_code == 200:
                self.finished.emit(True, data, "")
            else:
                self.finished.emit(False, data, data.get("error", f"HTTP {r.status_code}"))
        except Exception as e:
            self.finished.emit(False, {}, str(e))


def control_active_mpv(command):
    """Envoie une commande JSON IPC à toutes les instances mpv actives via /tmp/mpvsocket_*."""
    success = False
    for s in glob.glob("/tmp/mpvsocket_*"):
        try:
            sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            sock.settimeout(0.15)
            sock.connect(s)
            sock.sendall((json.dumps({"command": command}) + "\n").encode())
            sock.close()
            success = True
        except Exception:
            try:
                os.remove(s)
            except Exception:
                pass
    return success

_mpv_saved_volumes = {}

def duck_active_mpv(duck=True, target_volume=18):
    """Baisse le volume de mpv (audio ducking) quand Pixel parle et le restaure à la fin."""
    global _mpv_saved_volumes
    for s in glob.glob("/tmp/mpvsocket_*"):
        try:
            sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            sock.settimeout(0.2)
            sock.connect(s)
            if duck:
                if s not in _mpv_saved_volumes:
                    sock.sendall(b'{"command": ["get_property", "volume"]}\n')
                    try:
                        res = json.loads(sock.recv(1024).decode())
                        _mpv_saved_volumes[s] = res.get("data", 100.0)
                    except Exception:
                        _mpv_saved_volumes[s] = 100.0
                # Unpause et réglage du volume réduit pendant la voix de Pixel
                sock.sendall(b'{"command": ["set_property", "pause", false]}\n')
                try: sock.recv(512)
                except Exception: pass
                sock.sendall((json.dumps({"command": ["set_property", "volume", target_volume]}) + "\n").encode())
            else:
                orig_vol = _mpv_saved_volumes.pop(s, 100.0)
                sock.sendall((json.dumps({"command": ["set_property", "volume", orig_vol]}) + "\n").encode())
            sock.close()
        except Exception:
            pass

def ensure_acknowledged_sound():
    """Génère un carillon audio moderne et chaleureux (earcon) si non présent."""
    sounds_dir = os.path.join(os.path.dirname(os.path.abspath(__file__)), "sounds")
    os.makedirs(sounds_dir, exist_ok=True)
    sound_path = os.path.join(sounds_dir, "acknowledged.wav")
    if not os.path.exists(sound_path) or os.path.getsize(sound_path) < 1000:
        sample_rate = 44100
        duration = 0.22
        num_samples = int(sample_rate * duration)
        samples = []
        for i in range(num_samples):
            t = i / sample_rate
            if t < 0.08:
                freq = 587.33
                env = min(1.0, t / 0.015) * math.exp(-t * 8.0)
            else:
                t2 = t - 0.08
                freq = 880.0
                env = min(1.0, t2 / 0.015) * math.exp(-t2 * 12.0)
            val = (0.75 * math.sin(2 * math.pi * freq * t) +
                   0.20 * math.sin(2 * math.pi * freq * 2 * t) +
                   0.05 * math.sin(2 * math.pi * (freq / 2) * t))
            val *= env * 0.75
            ival = int(val * 32767.0)
            ival = max(-32768, min(32767, ival))
            samples.append(ival)
        with wave.open(sound_path, "w") as wf:
            wf.setnchannels(1)
            wf.setsampwidth(2)
            wf.setframerate(sample_rate)
            data = struct.pack(f"<{len(samples)}h", *samples)
            wf.writeframes(data)
    return sound_path

def ensure_thinking_sound():
    """Génère une alerte sonore moderne et discrète (earcon cristallin) indiquant la construction de la réponse."""
    sounds_dir = os.path.join(os.path.dirname(os.path.abspath(__file__)), "sounds")
    os.makedirs(sounds_dir, exist_ok=True)
    sound_path = os.path.join(sounds_dir, "thinking_alert.wav")
    if not os.path.exists(sound_path) or os.path.getsize(sound_path) < 1000:
        sample_rate = 44100
        duration = 0.42
        num_samples = int(sample_rate * duration)
        two_pi = 2.0 * math.pi
        master_gain = 0.28
        samples = []
        for i in range(num_samples):
            t = i / sample_rate
            sample = 0.0
            if t < 0.28:
                att = 0.5 * (1.0 - math.cos(math.pi * t / 0.012)) if t < 0.012 else 1.0
                env = att * math.exp(-t * 11.5)
                p1 = (0.74 * math.sin(two_pi * 659.25 * t) +
                      0.12 * math.sin(two_pi * 329.63 * t) +
                      0.14 * math.sin(two_pi * 1318.51 * t) * math.exp(-t * 10.5))
                sample += p1 * env
            if t >= 0.09:
                t2 = t - 0.09
                att = 0.5 * (1.0 - math.cos(math.pi * t2 / 0.014)) if t2 < 0.014 else 1.0
                env = att * math.exp(-t2 * 9.0)
                p2 = (0.80 * math.sin(two_pi * 987.77 * t2) +
                      0.14 * math.sin(two_pi * 1479.98 * t2) * math.exp(-t2 * 5.0) +
                      0.06 * math.sin(two_pi * 1975.53 * t2) * math.exp(-t2 * 15.0))
                sample += p2 * env
            if t > duration - 0.025:
                rem = max(0.0, (duration - t) / 0.025)
                sample *= 0.5 * (1.0 - math.cos(math.pi * rem))
            val = max(-1.0, min(1.0, sample * master_gain))
            samples.append(int(round(val * 32767.0)))
        with wave.open(sound_path, "w") as wf:
            wf.setnchannels(1)
            wf.setsampwidth(2)
            wf.setframerate(sample_rate)
            data = struct.pack(f"<{len(samples)}h", *samples)
            wf.writeframes(data)
    return sound_path

# Single-instance enforcement to prevent audio device contention (parec)
def ensure_single_instance():
    """Garantit qu'une seule instance de l'interface GUI s'exécute. Si une ancienne instance est bloquée en arrière-plan, la remplace proprement."""
    import fcntl
    import signal
    lock_path = os.path.join(tempfile.gettempdir(), "pixel_gui.lock")
    lock_file = open(lock_path, "a+")
    try:
        fcntl.flock(lock_file.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
    except (BlockingIOError, IOError):
        print("[GUI] ♻️ Fermeture de l'ancienne instance de pixel_gui.py en arrière-plan pour relancer la fenêtre...")
        try:
            lock_file.seek(0)
            old_pid_str = lock_file.read().strip()
            if old_pid_str.isdigit():
                old_pid = int(old_pid_str)
                if old_pid != os.getpid():
                    os.kill(old_pid, signal.SIGTERM)
                    time.sleep(0.4)
                    try:
                        os.kill(old_pid, signal.SIGKILL)
                    except ProcessLookupError:
                        pass
        except Exception:
            pass
        # Fallback: kill any other stuck pixel_gui.py processes
        try:
            my_pid = str(os.getpid())
            out = subprocess.check_output(["pgrep", "-f", "pixel_gui.py"], text=True)
            for line in out.splitlines():
                pid = line.strip()
                if pid and pid != my_pid:
                    try:
                        os.kill(int(pid), signal.SIGKILL)
                    except Exception:
                        pass
            time.sleep(0.3)
        except Exception:
            pass
        fcntl.flock(lock_file.fileno(), fcntl.LOCK_EX)

    lock_file.seek(0)
    lock_file.truncate()
    lock_file.write(str(os.getpid()))
    lock_file.flush()
    return lock_file

# Wake word patterns (supportant 'Pixel', 'Excel', 'Axel', 'Pique sel' et variantes Whisper phonétiques fréquentes)
WAKE_WORDS_CORE_PATTERN = r'(?:pixel|pixelle|pixels|picel|picsel|pixl|pixeul|pique[\s\-]*sel(?:le)?|pic[\s\-]*sel(?:le)?|pik[\s\-]*sel(?:le)?|excel|exel|axel|axelle|accel|bruxelles|pixar|picasso|pix|pics|fixel|bixel|bicelle|bicel|xl)'
WAKE_WORDS_PATTERN = re.compile(
    r'(.*?)\b' + WAKE_WORDS_CORE_PATTERN + r'\b[\s,:\-\.\!\?]*(.*)',
    re.IGNORECASE | re.DOTALL
)

# Constants
API_BASE = "http://127.0.0.1:8080"
SERVER_BIN = "./pixel"

class SSEReaderThread(QThread):
    proactive_received = pyqtSignal(str)
    
    def __init__(self):
        super().__init__()
        self.running = True
        self.response = None
        
    def stop(self):
        self.running = False
        if self.response:
            try:
                self.response.close()
            except Exception:
                pass
                
    def run(self):
        while self.running:
            try:
                # SSE request using stream=True and no timeout (long-lived)
                self.response = requests.get(
                    f"{API_BASE}/api/events",
                    headers={"X-Pixel-Device": "pc"},
                    stream=True,
                    timeout=None
                )
                for line in self.response.iter_lines():
                    if not self.running:
                        break
                    if line:
                        decoded = line.decode('utf-8')
                        if decoded.startswith("data: "):
                            try:
                                payload = json.loads(decoded[6:].strip())
                                if "proactive_message" in payload and self.running:
                                    self.proactive_received.emit(payload["proactive_message"])
                            except Exception:
                                pass
            except Exception:
                # Silent retry if server is restarting or connection drops
                time.sleep(2)

class ChatStreamThread(QThread):
    token_received = pyqtSignal(str)
    bridge_received = pyqtSignal(str)
    error_received = pyqtSignal(str)
    finished_stream = pyqtSignal()
    
    def __init__(self, message, sender="Marcelo"):
        super().__init__()
        self.message = message
        self.sender = sender
        self.running = True
        self.response = None
        
    def stop(self):
        self.running = False
        if self.response:
            try:
                self.response.close()
            except Exception:
                pass
        
    def run(self):
        try:
            self.response = requests.post(
                f"{API_BASE}/api/chat", 
                json={"message": self.message, "sender": self.sender, "device": "pc"}, 
                headers={"X-Pixel-Device": "pc"},
                stream=True, 
                timeout=(10, None)
            )
            for line in self.response.iter_lines():
                if not self.running:
                    break
                if line:
                    decoded = line.decode('utf-8')
                    if decoded.startswith("data: "):
                        try:
                            payload = json.loads(decoded[6:].strip())
                            if "error" in payload:
                                if self.running:
                                    self.error_received.emit(payload["error"])
                            elif payload.get("bridge_alert") or payload.get("bridge"):
                                if self.running:
                                    self.bridge_received.emit(payload.get("sound_url") or "thinking_alert")
                            elif "chunk" in payload:
                                if self.running:
                                    self.token_received.emit(payload["chunk"])
                        except Exception:
                            pass
        except Exception as e:
            if self.running:
                self.error_received.emit(str(e))
        finally:
            if self.running:
                self.finished_stream.emit()

class SleepThread(QThread):
    finished_signal = pyqtSignal()
    
    def __init__(self):
        super().__init__()
        self.running = True
        
    def stop(self):
        self.running = False
        
    def run(self):
        try:
            requests.post(f"{API_BASE}/api/force_sleep", timeout=30)
        except Exception:
            pass
        if self.running:
            self.finished_signal.emit()

class TranscribeThread(QThread):
    finished_signal = pyqtSignal(str, dict)
    
    def __init__(self, wav_path, engine="browser", force_speaker_verify=False):
        super().__init__()
        self.wav_path = wav_path
        self.engine = engine
        self.force_speaker_verify = force_speaker_verify
        self.running = True
        
    def stop(self):
        self.running = False
        
    def _transcribe_google_speech(self, wav_path):
        """Reconnaissance vocale cloud officielle du navigateur (Chromium / Google Web Speech API)."""
        flac_path = wav_path + ".flac"
        cmd = ["ffmpeg", "-y", "-i", wav_path, "-ar", "16000", "-ac", "1", "-c:a", "flac", flac_path]
        subprocess.run(cmd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True)
        try:
            with open(flac_path, 'rb') as f:
                flac_data = f.read()
            key = "AIzaSyBOti4mM-6x9WDnZIjIeyEU21OpBXqWBgw"
            url = f"http://www.google.com/speech-api/v2/recognize?client=chromium&lang=fr-FR&key={key}&pFilter=0"
            req = urllib.request.Request(url, data=flac_data, headers={"Content-Type": "audio/x-flac; rate=16000"})
            with urllib.request.urlopen(req, timeout=10) as resp:
                for line in resp:
                    if not self.running:
                        break
                    line = line.decode('utf-8').strip()
                    if line:
                        data = json.loads(line)
                        if "result" in data and data["result"]:
                            alts = data["result"][0].get("alternative", [])
                            if alts:
                                return alts[0].get("transcript", "").strip()
        finally:
            try: os.unlink(flac_path)
            except Exception: pass
        return ""

    def run(self):
        text = ""
        meta = {}
        
        # 1. Moteur Navigateur Web (Google Speech API - contourné si Phase 2 active car la vérification ONNX tourne côté serveur)
        if self.engine == "browser" and not self.force_speaker_verify and self.running:
            try:
                text = self._transcribe_google_speech(self.wav_path)
                if text:
                    print(f"[GUI] Transcription Navigateur Web (Google Speech) : '{text}'")
            except Exception as e:
                print(f"[GUI] Erreur Google Speech, fallback vers Whisper : {e}")
                text = ""

        # 2. Fallback ou mode Whisper local (+ signature vocale ONNX + porte d'adresse)
        if not text and self.running:
            try:
                with open(self.wav_path, 'rb') as f:
                    files = {'file': ('mic.wav', f, 'audio/wav')}
                    r = requests.post(
                        f"{API_BASE}/api/voice/transcribe",
                        files=files,
                        headers={"X-Pixel-Device": "pc"},
                        timeout=45
                    )
                    if r.status_code == 200:
                        data = r.json()
                        meta = data
                        text = data.get("text", "").strip()
                        if data.get("speaker_available"):
                            print(
                                f"[GUI] Signature vocale : owner={data.get('is_owner')} "
                                f"score={data.get('speaker_score', 0):.3f} mode={data.get('speaker_mode')} "
                                f"reason={data.get('speaker_reason')} intent={data.get('address_intent')} "
                                f"accept={data.get('should_accept')}"
                            )
                        # Filter Whisper hallucinations
                        if len(text) < 3 or re.search(r'^(.{10,50})\1{2,}', text):
                            text = ""
                        elif text:
                            print(f"[GUI] Transcription Whisper local : '{text}'")
            except Exception as e:
                print(f"[GUI] Erreur transcription Whisper : {e}")
        
        try: os.unlink(self.wav_path)
        except Exception: pass
            
        if self.running:
            self.finished_signal.emit(text, meta)

class SpeakerEnrollThread(QThread):
    finished_signal = pyqtSignal(bool, str, dict)

    def __init__(self, phrase: str, duration_sec: float = 3.5):
        super().__init__()
        self.phrase = phrase
        self.duration_sec = duration_sec

    def run(self):
        import wave
        wav_path = os.path.join(tempfile.gettempdir(), f"pixel_enroll_{int(time.time()*1000)}.wav")
        proc = None
        try:
            target_bytes = int(16000 * 2 * self.duration_sec)
            proc = subprocess.Popen(
                ["parec", "-d", "@DEFAULT_SOURCE@", "--channels=1", "--rate=16000", "--format=s16le", "--latency-msec=50"],
                stdout=subprocess.PIPE,
                stderr=subprocess.DEVNULL
            )
            pcm = bytearray()
            while len(pcm) < target_bytes:
                chunk = proc.stdout.read(min(4096, target_bytes - len(pcm)))
                if not chunk:
                    break
                pcm.extend(chunk)
            proc.terminate()
            try:
                proc.wait(timeout=1)
            except Exception:
                proc.kill()

            if len(pcm) < 16000 * 2 * 0.8:
                self.finished_signal.emit(False, "Audio capturé trop court (< 0,8s).", {})
                return

            with wave.open(wav_path, "wb") as wf:
                wf.setnchannels(1)
                wf.setsampwidth(2)
                wf.setframerate(16000)
                wf.writeframes(bytes(pcm))

            with open(wav_path, "rb") as f:
                r = requests.post(
                    f"{API_BASE}/api/voice/speaker/enroll",
                    files={"file": ("enroll.wav", f, "audio/wav")},
                    data={"device": "pc-gui", "phrase": self.phrase},
                    timeout=15
                )
            if r.status_code == 200:
                self.finished_signal.emit(True, "", r.json())
            else:
                self.finished_signal.emit(False, r.text.strip() or f"HTTP {r.status_code}", {})
        except Exception as e:
            if proc is not None:
                try:
                    proc.terminate()
                except Exception:
                    pass
            self.finished_signal.emit(False, str(e), {})
        finally:
            try:
                if os.path.exists(wav_path):
                    os.unlink(wav_path)
            except Exception:
                pass

class TTSDownloadThread(QThread):
    finished_signal = pyqtSignal(str) # Emits local_wav_path
    
    def __init__(self, sentence, rate, pitch):
        super().__init__()
        self.sentence = sentence
        self.rate = rate
        self.pitch = pitch
        self.temp_file = os.path.join(tempfile.gettempdir(), f"tts_{int(time.time()*1000)}.wav")
        self.running = True
        self.response = None
        
    def stop(self):
        self.running = False
        if self.response:
            try:
                self.response.close()
            except Exception:
                pass
        
    def run(self):
        try:
            url = f"{API_BASE}/api/voice/speak?text={requests.utils.quote(self.sentence)}&rate={self.rate}&pitch={self.pitch}"
            self.response = requests.get(url, timeout=40, stream=True)
            if self.running and self.response.status_code == 200:
                with open(self.temp_file, 'wb') as f:
                    for chunk in self.response.iter_content(chunk_size=4096):
                        if not self.running:
                            break
                        f.write(chunk)
                if self.running:
                    self.finished_signal.emit(self.temp_file)
                    return
        except Exception as e:
            if self.running:
                print(f"[GUI] Erreur téléchargement TTS : {e}")
        try:
            if os.path.exists(self.temp_file):
                os.unlink(self.temp_file)
        except Exception:
            pass
        if self.running:
            self.finished_signal.emit("")

class RecordReaderThread(QThread):
    finished_signal = pyqtSignal(str) # Emits wav_path
    speech_started_signal = pyqtSignal() # Emits when speech begins for barge-in
    
    def __init__(self, is_handsfree=False, is_wake_active=False, is_no_wake=False):
        super().__init__()
        self.is_handsfree = is_handsfree
        self.is_wake_active = is_wake_active
        self.is_no_wake = is_no_wake
        self.temp_wav_path = os.path.join(tempfile.gettempdir(), f"mic_{int(time.time()*1000)}.wav")
        self.process = None
        self.should_stop = False
        
    def stop(self):
        self.should_stop = True
        if self.process:
            try:
                self.process.terminate()
            except Exception:
                pass
                
    def run(self):
        import struct
        import math
        
        # Start parec subprocess streaming to stdout with real-time unbuffered default source capture
        try:
            self.process = subprocess.Popen(
                ["parec", "-d", "@DEFAULT_SOURCE@", "--channels=1", "--rate=16000", "--format=s16le", "--latency-msec=50"],
                stdout=subprocess.PIPE,
                stderr=subprocess.DEVNULL
            )
        except Exception as e:
            print(f"[GUI] Erreur lancement parec : {e}")
            self.finished_signal.emit("")
            return
            
        # Dynamic adaptive noise floor VAD with DC offset removal — VAD v2
        from collections import deque
        pre_roll = deque(maxlen=20)     # ~640ms de pré-roll audio avant détection de la voix
        audio_data = bytearray()
        noise_floor = 450.0     # Valeur initiale basse (niveaux parec s16le typiques : 150–600)
        speech_detected = False
        speech_start_time = None
        silence_start_time = None
        silence_frame_count = 0         # Hysteresis : frames consécutives de silence confirmé
        voice_frame_count = 0           # Frames consécutives au-dessus du seuil
        SILENCE_HYSTERESIS = 4          # Nombre de frames silencieuses avant démarrage du compteur
        start_time = time.time()
        min_speech_ms = 280             # Durée minimale de parole pour déclencher la transcription
        
        while not self.should_stop:
            # Read a small chunk (1024 bytes = 512 samples = ~32ms of audio)
            chunk = self.process.stdout.read(1024)
            if not chunk:
                break
                
            # Analyze AC volume (with DC offset removal)
            num_samples = len(chunk) // 2
            if num_samples > 0:
                try:
                    samples = struct.unpack(f"{num_samples}h", chunk)
                    mean = sum(samples) / num_samples
                    ac_rms = math.sqrt(sum((s - mean)**2 for s in samples) / num_samples)
                except Exception:
                    ac_rms = 0
                
                now = time.time()
                
                # Adapt background noise floor dynamically — mise à jour lente (τ ≈ 17 frames)
                # uniquement hors parole, avec plafond à 1000 pour éviter la dérive sur le bruit ambiant/musique
                if not speech_detected:
                    noise_floor = noise_floor * 0.94 + min(ac_rms, 1000.0) * 0.06
                
                # Seuil dynamique adapté :
                # - En écoute active (l'utilisateur pose sa question) : très sensible (550-1500)
                # - En veille passive (détection du mot d'éveil "Pixel") : calibré (700-1800)
                if self.is_wake_active:
                    threshold = max(550.0, min(1500.0, noise_floor * 1.5))
                else:
                    threshold = max(700.0, min(1800.0, noise_floor * 1.8))
                
                # Check for speech detection
                if ac_rms > threshold:
                    voice_frame_count += 1
                    if not speech_detected:
                        if voice_frame_count >= 2:
                            speech_start_time = now
                            speech_detected = True
                            for prev_chunk in pre_roll:
                                audio_data.extend(prev_chunk)
                            pre_roll.clear()
                            self.speech_started_signal.emit()
                    else:
                        # Si le silence était déjà entamé, il faut au moins 3 frames consécutives de voix pour l'annuler
                        # Cela protège contre les transitoires/percussions de fond d'une musique
                        if voice_frame_count >= 3:
                            silence_start_time = None
                            silence_frame_count = 0
                    audio_data.extend(chunk)
                else:
                    voice_frame_count = 0
                    if speech_detected:
                        audio_data.extend(chunk)
                        # Silence potentiel — hysteresis avant de démarrer le compteur
                        silence_frame_count += 1
                        if silence_frame_count >= SILENCE_HYSTERESIS:
                            if silence_start_time is None:
                                silence_start_time = now
                            else:
                                silence_dur = now - silence_start_time
                                speech_dur = (silence_start_time - speech_start_time) * 1000
                                # Délais de silence adaptatifs pour autoriser les questions longues en plusieurs phrases :
                                # - Mot-clé court seul ("Pixel") en veille wake-word : coupure rapide à 0.55s
                                # - Questions expliquées en plusieurs phrases : tolère jusqu'à 2.40s de respiration/réflexion
                                if self.is_wake_active or self.is_no_wake or not self.is_handsfree:
                                    if speech_dur < 1500:
                                        adaptive_delay = 1.15
                                    elif speech_dur < 4500:
                                        adaptive_delay = 1.85
                                    else:
                                        adaptive_delay = 2.40
                                else:
                                    # Veille passive avec mot-clé ("Pixel")
                                    if speech_dur < 1200:
                                        adaptive_delay = 0.55
                                    elif speech_dur < 4500:
                                        adaptive_delay = 1.65
                                    else:
                                        adaptive_delay = 2.20
                                
                                if silence_dur > adaptive_delay:
                                    if speech_dur > min_speech_ms:
                                        print(f"[GUI] VAD v2 : parole={int(speech_dur)}ms, silence={int(silence_dur*1000)}ms, seuil={threshold:.0f} → Transcription")
                                        break
                                    else:
                                        # Bruit impulsif trop court (< 280ms) : réinitialiser sans couper l'écoute
                                        speech_detected = False
                                        speech_start_time = None
                                        silence_start_time = None
                                        silence_frame_count = 0
                                        audio_data.clear()
                    else:
                        # Hors parole : conserver uniquement les ~640ms précédant la voix
                        pre_roll.append(chunk)
                        # Auto-refresh du buffer audio pour éviter la dérive de parec PipeWire :
                        # En mode mains-libres passif : cycle de 10s max sans parole
                        # En écoute active : cycle de 6s max sans parole pour préserver la réactivité
                        timeout_silence = 6.0 if self.is_wake_active else 10.0
                        if self.is_handsfree and (now - start_time > timeout_silence):
                            # Cycle d'auto-refresh sans parole détectée
                            break
                        elif not self.is_handsfree and (now - start_time > 15.0):
                            print("[GUI] Aucune voix détectée en 15s (mode manuel)")
                            break
                            
            # Max speech duration safety:
            # En écoute active, mode sans mot-clé (no_wake) ou mode manuel : jusqu'à 60s pour expliquer une question complète.
            # En veille passive mot-clé : jusqu'à 25s (permet "Pixel, <question longue>" d'un seul trait).
            if self.is_wake_active or self.is_no_wake or not self.is_handsfree:
                max_speech_dur = 60.0
            else:
                max_speech_dur = 25.0
            if speech_detected and speech_start_time and (time.time() - speech_start_time > max_speech_dur):
                print(f"[GUI] Durée max de parole atteinte ({max_speech_dur}s, wake_active={self.is_wake_active}, no_wake={self.is_no_wake})")
                break
                
        # Terminate subprocess
        if self.process:
            try:
                self.process.terminate()
                self.process.wait(timeout=1)
            except Exception:
                pass
                
        if self.should_stop:
            return

        # Write WAV file uniquement si une vraie parole a été détectée
        if speech_detected and len(audio_data) > 44:
            if AudioWavWriter.write_wav_header_from_bytes(audio_data, self.temp_wav_path):
                self.finished_signal.emit(self.temp_wav_path)
                return
                
        self.finished_signal.emit("")

class AudioWavWriter:
    @staticmethod
    def write_wav_header(raw_path, wav_path, sample_rate=16000, channels=1, bits_per_sample=16):
        if not os.path.exists(raw_path):
            return False
        with open(raw_path, 'rb') as raw_file:
            raw_data = raw_file.read()
            
        data_size = len(raw_data)
        # 44-byte WAV header
        header = struct.pack('<4sI4s', b'RIFF', 36 + data_size, b'WAVE')
        header += struct.pack('<4sIHHIIHH', b'fmt ', 16, 1, channels, sample_rate, 
                              sample_rate * channels * (bits_per_sample // 8), 
                              channels * (bits_per_sample // 8), bits_per_sample)
        header += struct.pack('<4sI', b'data', data_size)
        
        with open(wav_path, 'wb') as wav_file:
            wav_file.write(header)
            wav_file.write(raw_data)
        return True

    @staticmethod
    def write_wav_header_from_bytes(raw_bytes, wav_path, sample_rate=16000, channels=1, bits_per_sample=16):
        try:
            data_size = len(raw_bytes)
            # 44-byte WAV header
            header = struct.pack('<4sI4s', b'RIFF', 36 + data_size, b'WAVE')
            header += struct.pack('<4sIHHIIHH', b'fmt ', 16, 1, channels, sample_rate, 
                                  sample_rate * channels * (bits_per_sample // 8), 
                                  channels * (bits_per_sample // 8), bits_per_sample)
            header += struct.pack('<4sI', b'data', data_size)
            
            with open(wav_path, 'wb') as wav_file:
                wav_file.write(header)
                wav_file.write(raw_bytes)
            return True
        except Exception as e:
            print(f"[GUI] Erreur écriture WAV en mémoire : {e}")
            return False

def format_timestamp(ts=None):
    if not ts:
        return datetime.now().strftime("%H:%M")
    if isinstance(ts, str):
        try:
            if "T" in ts:
                date_part, rest = ts.split("T", 1)
                time_part = rest[:5]
                today_str = datetime.now().strftime("%Y-%m-%d")
                if date_part == today_str:
                    return time_part
                else:
                    d_split = date_part.split("-")
                    return f"{d_split[2]}/{d_split[1]} {time_part}"
            elif len(ts) >= 5:
                return ts[:5]
        except Exception:
            return str(ts)
    return datetime.now().strftime("%H:%M")

def parse_markdown(text):
    if not text:
        return ""
    
    # Code blocks (```lang ... ```)
    def repl_codeblock(m):
        code = m.group(2).strip()
        code = code.replace("<", "&lt;").replace(">", "&gt;")
        return f'<pre style="background-color: #090d16; border: 1px solid rgba(255, 255, 255, 0.12); border-radius: 8px; padding: 10px 14px; color: #38bdf8; font-family: monospace; font-size: 13px; margin: 8px 0;"><code>{code}</code></pre>'
    
    text = re.sub(r'```([a-zA-Z0-9_+-]*)\n(.*?)```', repl_codeblock, text, flags=re.DOTALL)
    
    # Inline code (`...`)
    text = re.sub(r'`([^`]+)`', r'<code style="background-color: rgba(255, 255, 255, 0.12); color: #f472b6; padding: 2px 6px; border-radius: 4px; font-family: monospace; font-size: 13px;">\1</code>', text)
    
    # Headers
    text = re.sub(r'^#### (.*$)', r'<h4 style="color:#c084fc; margin-top:10px; margin-bottom:4px; font-size: 15px;">\1</h4>', text, flags=re.MULTILINE)
    text = re.sub(r'^### (.*$)', r'<h3 style="color:#c084fc; margin-top:12px; margin-bottom:6px; font-size: 16px;">\1</h3>', text, flags=re.MULTILINE)
    text = re.sub(r'^## (.*$)', r'<h2 style="color:#c084fc; margin-top:14px; margin-bottom:8px; font-size: 18px;">\1</h2>', text, flags=re.MULTILINE)
    text = re.sub(r'^# (.*$)', r'<h1 style="color:#c084fc; margin-top:16px; margin-bottom:10px; font-size: 20px;">\1</h1>', text, flags=re.MULTILINE)
    
    # Bold
    text = re.sub(r'\*\*(.*?)\*\*', r'<strong style="color:#ffffff;">\1</strong>', text)
    
    # Italic
    text = re.sub(r'\*(.*?)\*', r'<em>\1</em>', text)
    
    # Links
    text = re.sub(r'\[([^\]]+)\]\(([^)]+)\)', r'<a href="\2" style="color:#38bdf8; text-decoration:none; font-weight:600;">\1</a>', text)
    
    # Lists
    text = re.sub(r'^\s*-\s+(.*$)', r'<li style="margin-left:15px; margin-bottom:4px;">\1</li>', text, flags=re.MULTILINE)
    
    # Replace newlines with <br>
    text = text.replace('\n', '<br>')
    
    # Clean up duplicate <br> before block tags
    text = re.sub(r'(<\/h[1-4]>|<pre[^>]*>.*?<\/pre>|<li[^>]*>.*<\/li>)<br>', r'\1', text)
    text = re.sub(r'<br>(<h[1-4]>|<pre[^>]*>|<li[^>]*>)', r'\1', text)
    
    return text

def format_response_html(text):
    response_text = text
    thought_text = ""
    
    thought_markers = [
        "**Pensée interne de Pixel :**",
        "**Pensée interne de Pixel:**",
        "Pensée interne de Pixel :",
        "Pensée interne de Pixel:",
        "**Pensée interne :**",
        "**Pensée interne:**",
        "Pensée interne :",
        "Pensée interne:"
    ]
    
    marker_index = -1
    marker_length = 0
    for marker in thought_markers:
        idx = response_text.find(marker)
        if idx != -1:
            marker_index = idx
            marker_length = len(marker)
            break
            
    if marker_index != -1:
        thought_text = response_text[marker_index + marker_length:].strip()
        response_text = response_text[:marker_index].strip()
        thought_text = re.sub(r'^[\s*_~]+|[\s*_~]+$', '', thought_text)
        
    direct_markers = [
        "**Réponse directe :**",
        "**Réponse directe:**",
        "Réponse directe :",
        "Réponse directe:",
        "**Réponse :**",
        "**Réponse:**",
        "Réponse :",
        "Réponse:"
    ]
    
    for marker in direct_markers:
        if response_text.startswith(marker):
            response_text = response_text[len(marker):].strip()
            break
            
    response_text = re.sub(r'^[\s*_~]+|[\s*_~]+$', '', response_text)
    
    formatted_response = parse_markdown(response_text)
    formatted_thought = parse_markdown(thought_text) if thought_text else ""
    
    if thought_text:
        return f"""
        <div class="direct-reply">{formatted_response}</div>
        <div style="background-color: rgba(124, 58, 237, 0.08); border-left: 3px solid #8b5cf6; padding: 10px 14px; margin-top: 10px; border-radius: 8px;">
            <div style="color: #c084fc; font-weight: bold; font-size: 0.85em; margin-bottom: 4px;">
                💡 Pensée interne de Pixel
            </div>
            <div style="color: #cbd5e1; font-style: italic; font-size: 0.9em; line-height: 1.4;">{formatted_thought}</div>
        </div>
        """
        
    return formatted_response

class MainWindow(QMainWindow):
    def __init__(self):
        super().__init__()
        self.server_process = None
        self._active_threads = set()
        self.sse_thread = None
        self.chat_thread = None
        self.record_thread = None
        self.transcribe_thread = None
        self.tts_thread = None
        self.sleep_thread = None
        self.is_recording = False
        self.audio_source = None
        self.temp_raw_file = None
        self.voice_rate = 1.0
        self.voice_pitch = 1.0
        self.continuous_voice = True
        self.handsfree_no_wake = False
        self.voice_enabled = True
        self.stt_engine = "browser"
        self.chat_failed = False
        
        # Audio Player setup
        self.media_player = QMediaPlayer()
        self.audio_output = QAudioOutput()
        self.media_player.setAudioOutput(self.audio_output)
        self.media_player.mediaStatusChanged.connect(self._on_media_status_changed)
        
        # Earcon chime sound for voice comprehension acknowledgment
        self.ack_sound_path = ensure_acknowledged_sound()
        self.ack_sound = QSoundEffect(self)
        if os.path.exists(self.ack_sound_path):
            self.ack_sound.setSource(QUrl.fromLocalFile(self.ack_sound_path))
            self.ack_sound.setVolume(0.7)

        # Discreet modern earcon indicating response construction is in progress
        self.thinking_sound_path = ensure_thinking_sound()
        self.thinking_sound = QSoundEffect(self)
        if os.path.exists(self.thinking_sound_path):
            self.thinking_sound.setSource(QUrl.fromLocalFile(self.thinking_sound_path))
            self.thinking_sound.setVolume(0.45)
        
        # Wake word state for hands-free dialogue
        self.is_wake_active = False
        self.wake_active_timer = QTimer(self)
        self.wake_active_timer.setSingleShot(True)
        self.wake_active_timer.timeout.connect(self._on_wake_active_timeout)
        
        # TTS queue
        self.speech_queue = []
        self.speech_buffer = ""
        self.is_speaking_sentence = False
        self.is_speaking_session = False
        self.is_stream_finished = False
        
        self.setWindowTitle("Pixel - Compagnon Conscient")
        self.resize(950, 750)
        
        # Start Go backend server
        self.start_backend_server()
        
        # Setup UI
        self.setup_ui()
        self.apply_qss()
        
        # Timer for polling server info
        self.poll_timer = QTimer(self)
        self.poll_timer.timeout.connect(self.poll_server_data)
        
        # Connection check before loading data
        self.connection_retry_count = 0
        self.init_timer = QTimer(self)
        self.init_timer.timeout.connect(self.check_connection_and_init)
        self.init_timer.start(500)
        
        # Switch audio cards to duplex automatically
        self.ensure_duplex_profile()
        
        # Activate hands-free mode and microphone recording by default at launch
        self.set_handsfree(self.continuous_voice)
        
    def _track_thread(self, thread):
        """Maintient une référence forte sur le QThread tant qu'il tourne pour éviter son garbage-collection prématuré."""
        if thread is not None:
            self._active_threads.add(thread)
            thread.finished.connect(lambda: self._active_threads.discard(thread))

    def _safe_stop_thread(self, attr_name, wait_ms=1000):
        """Arrête un worker thread en cours de façon sécurisée avant réassignation."""
        thread = getattr(self, attr_name, None)
        if thread is not None:
            if hasattr(thread, "stop"):
                try:
                    thread.stop()
                except Exception:
                    pass
            if thread.isRunning():
                thread.wait(wait_ms)
            setattr(self, attr_name, None)
        
    def ensure_duplex_profile(self):
        print("[GUI] Configuration audio native PipeWire (serveur par défaut CachyOS)...")
        try:
            # 1. Forcer le profil stéréo analogique sur le contrôleur Ryzen HD Audio (évite le basculement sur surround-40)
            subprocess.run(["pactl", "set-card-profile", "alsa_card.pci-0000_64_00.1", "off"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            subprocess.run(["pactl", "set-card-profile", "alsa_card.pci-0000_65_00.6", "output:analog-stereo+input:analog-stereo"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            subprocess.run(["pactl", "set-default-sink", "alsa_output.pci-0000_65_00.6.analog-stereo"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            subprocess.run(["pactl", "set-default-source", "alsa_input.pci-0000_65_00.6.analog-stereo"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

            # 2. Utilisation du serveur par défaut de CachyOS : PipeWire / WirePlumber (volume par défaut à 40%)
            subprocess.run(["wpctl", "set-mute", "@DEFAULT_AUDIO_SINK@", "0"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            subprocess.run(["wpctl", "set-volume", "@DEFAULT_AUDIO_SINK@", "0.4"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            subprocess.run(["wpctl", "set-mute", "@DEFAULT_AUDIO_SOURCE@", "0"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            subprocess.run(["wpctl", "set-volume", "@DEFAULT_AUDIO_SOURCE@", "1.0"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

            # 3. Réglage précis et persistant du microphone (ALC285) : niveau optimal à 80% + Boost 1 (+10dB), sans saturation
            subprocess.run(["amixer", "-c", "Generic_1", "set", "Internal Mic", "cap"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            subprocess.run(["amixer", "-c", "Generic_1", "set", "Internal Mic Boost", "1"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            subprocess.run(["amixer", "-c", "Generic_1", "set", "Capture", "cap"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            subprocess.run(["amixer", "-c", "Generic_1", "set", "Capture", "80%"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

            # 4. Sécurité matérielle ALC285 (ROG Zephyrus G14) via le script dédié s'il existe
            fix_script = os.path.expanduser("~/.bin/audio-fix.sh")
            if os.path.exists(fix_script):
                sinks_out = subprocess.run(["pactl", "list", "sinks"], capture_output=True, text=True).stdout
                if "Active Port: analog-output-headphones" in sinks_out:
                    subprocess.run(["bash", fix_script, "headphones"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                else:
                    subprocess.run(["bash", fix_script, "speakers"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            else:
                subprocess.run(["amixer", "-c", "Generic_1", "sset", "Speaker", "unmute", "100%"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                subprocess.run(["amixer", "-c", "Generic_1", "sset", "Bass Speaker", "unmute"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                subprocess.run(["amixer", "-c", "Generic_1", "sset", "Master", "unmute", "40%"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

            # Garantir le volume de sortie PipeWire à 40% après l'initialisation matérielle ALSA
            subprocess.run(["wpctl", "set-volume", "@DEFAULT_AUDIO_SINK@", "0.4"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        except Exception as e:
            print(f"[GUI] Erreur configuration audio PipeWire : {e}")
            
    def start_backend_server(self):
        # Check if server is already running on port 8080
        try:
            requests.get(f"{API_BASE}/api/system_status", timeout=1)
            print("[GUI] Le serveur Pixel est déjà en cours d'exécution.")
            return
        except Exception:
            pass
            
        print("[GUI] Démarrage du serveur backend Pixel...")
        bin_path = SERVER_BIN
        if not os.path.exists(bin_path):
            bin_path = "./bin/pixel"
            
        if os.path.exists(bin_path):
            try:
                self.server_process = subprocess.Popen(
                    [bin_path],
                    cwd=os.getcwd(),
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL
                )
                print(f"[GUI] Serveur Pixel lancé avec succès (PID: {self.server_process.pid})")
            except Exception as e:
                print(f"[GUI] Erreur lors du lancement du serveur : {e}")
        else:
            QMessageBox.critical(
                self, 
                "Erreur", 
                "Impossible de trouver le binaire 'pixel' dans le dossier racine ou dans ./bin."
            )

    def check_connection_and_init(self):
        try:
            requests.get(f"{API_BASE}/api/system_status", timeout=1)
            self.init_timer.stop()
            print("[GUI] Connexion établie avec le serveur backend.")
            self.load_initial_data()
            self.poll_timer.start(10000) # Every 10 seconds for general stats
            
            # Start SSE thread
            self._safe_stop_thread("sse_thread", 500)
            self.sse_thread = SSEReaderThread()
            self._track_thread(self.sse_thread)
            self.sse_thread.proactive_received.connect(self.handle_proactive_message, Qt.ConnectionType.QueuedConnection)
            self.sse_thread.start()

            # Ensure hands-free microphone recording is active once connected
            if self.continuous_voice and not self.is_recording and not self.is_speaking_session and not self.is_speaking_sentence:
                self.start_microphone_recording()
        except Exception:
            self.connection_retry_count += 1
            self.chat_display.setHtml(
                f"<div style='color:#9ca3af; text-align:center; margin-top:20px;'>"
                f"Connexion au serveur Pixel en cours... (tentative {self.connection_retry_count})</div>"
            )
            if self.connection_retry_count > 20:
                self.init_timer.stop()
                QMessageBox.critical(
                    self, 
                    "Erreur de Connexion", 
                    "Le serveur Pixel ne répond pas. Vérifiez que le binaire s'exécute correctement."
                )

    def load_initial_data(self):
        self.fetch_chat_history()
        self.poll_server_data()
        self.fetch_tasks()
        self.fetch_llm_settings()
        self.fetch_gmail_settings()
        self.fetch_vision_settings()
        self.fetch_speaker_profile()
        
        # Start a faster timer for Tasks (every 2s)
        self.tasks_timer = QTimer(self)
        self.tasks_timer.timeout.connect(self.fetch_tasks)
        self.tasks_timer.start(2000)

    def setup_ui(self):
        # Central widget is a QHBoxLayout split into Sidebar and Main Area
        main_widget = QWidget()
        self.setCentralWidget(main_widget)
        main_layout = QHBoxLayout(main_widget)
        main_layout.setContentsMargins(0, 0, 0, 0)
        main_layout.setSpacing(0)
        
        # Splitter to allow resizing sidebar
        splitter = QSplitter(Qt.Orientation.Horizontal)
        main_layout.addWidget(splitter)
        
        # 1. Sidebar (Console)
        sidebar = QFrame()
        sidebar.setObjectName("sidebar")
        sidebar.setMinimumWidth(280)
        sidebar_layout = QVBoxLayout(sidebar)
        sidebar_layout.setContentsMargins(15, 15, 15, 15)
        sidebar_layout.setSpacing(15)
        
        # Header
        sb_header = QHBoxLayout()
        sb_title = QLabel("Console Système")
        sb_title.setStyleSheet("font-size: 1.1em; font-weight: bold; letter-spacing: 0.5px;")
        self.status_led = QLabel()
        self.status_led.setFixedSize(10, 10)
        self.status_led.setStyleSheet("background-color: #10b981; border-radius: 5px;")
        sb_header.addWidget(sb_title)
        sb_header.addStretch()
        sb_header.addWidget(self.status_led)
        sidebar_layout.addLayout(sb_header)
        
        # Nervous system block (Survie)
        survie_block = QFrame()
        survie_block.setObjectName("survieBlock")
        survie_layout = QVBoxLayout(survie_block)
        survie_layout.setSpacing(8)
        
        survie_title = QLabel("SYSTÈME NERVEUX (SURVIE)")
        survie_title.setStyleSheet("color: #a78bfa; font-size: 0.8em; font-weight: bold; letter-spacing: 1px;")
        survie_layout.addWidget(survie_title)
        
        self.lbl_internet = QLabel("Internet: En attente...")
        self.lbl_ram = QLabel("RAM: -- %")
        self.lbl_cpu = QLabel("CPU (1m): -- / --")
        
        survie_layout.addWidget(self.lbl_internet)
        survie_layout.addWidget(self.lbl_ram)
        survie_layout.addWidget(self.lbl_cpu)
        sidebar_layout.addWidget(survie_block)
        
        # Live log console
        log_title = QLabel("📋 FLUX EN TEMPS RÉEL")
        log_title.setStyleSheet("color: #60a5fa; font-size: 0.8em; font-weight: bold; letter-spacing: 1px; margin-top: 10px;")
        sidebar_layout.addWidget(log_title)
        
        self.log_console = QTextEdit()
        self.log_console.setObjectName("sysLogs")
        self.log_console.setReadOnly(True)
        sidebar_layout.addWidget(self.log_console)
        
        # Force Sleep button
        self.btn_sleep = QPushButton("Forcer Sommeil (Sauvegarder)")
        self.btn_sleep.setIcon(QIcon.fromTheme("system-suspend"))
        self.btn_sleep.clicked.connect(self.trigger_force_sleep)
        sidebar_layout.addWidget(self.btn_sleep)
        
        splitter.addWidget(sidebar)
        
        # 2. Main Tab widget
        self.tabs = QTabWidget()
        splitter.addWidget(self.tabs)
        
        # Tab 1: Chat Window (Dialogue)
        chat_tab = QWidget()
        chat_tab_layout = QVBoxLayout(chat_tab)
        chat_tab_layout.setContentsMargins(15, 15, 15, 15)
        chat_tab_layout.setSpacing(12)
        
        # Chat header Actions
        chat_header = QHBoxLayout()
        chat_title = QLabel("Pixel - Discussion")
        chat_title.setStyleSheet("font-size: 1.2em; font-weight: bold; color: #a78bfa;")
        chat_header.addWidget(chat_title)
        chat_header.addStretch()

        # Studio DJ Console button (opens Mixxx-style DJ interface)
        self.btn_dj_studio = QPushButton("🎛️ Studio DJ")
        self.btn_dj_studio.setToolTip("Ouvrir la console DJ Studio (style Mixxx)")
        self.btn_dj_studio.setStyleSheet(
            "QPushButton { background-color: #164e63; color: #e0f2fe; border: 1px solid #22d3ee; "
            "border-radius: 6px; padding: 5px 11px; font-weight: bold; }"
            "QPushButton:hover { background-color: #0e7490; }"
        )
        self.btn_dj_studio.clicked.connect(self.open_dj_studio)
        chat_header.addWidget(self.btn_dj_studio)

        # Speaker toggle button
        self.btn_speaker = QPushButton("🔊 Voix")
        self.btn_speaker.setCheckable(True)
        self.btn_speaker.setChecked(True)
        self.btn_speaker.clicked.connect(self.toggle_voice)
        chat_header.addWidget(self.btn_speaker)
        
        # Hands-free toggle button
        self.btn_handsfree = QPushButton("🙌 Mains Libres")
        self.btn_handsfree.setCheckable(True)
        self.btn_handsfree.setChecked(self.continuous_voice)
        self.btn_handsfree.clicked.connect(lambda checked: self.set_handsfree(checked))
        chat_header.addWidget(self.btn_handsfree)
        
        chat_tab_layout.addLayout(chat_header)
        
        # Text display area
        self.chat_display = QTextBrowser()
        self.chat_display.setOpenExternalLinks(True)
        self.chat_display.setLineWrapMode(QTextBrowser.LineWrapMode.WidgetWidth)
        self.chat_display.setHorizontalScrollBarPolicy(Qt.ScrollBarPolicy.ScrollBarAlwaysOff)
        chat_tab_layout.addWidget(self.chat_display)
        
        # Input block
        input_bar = QHBoxLayout()
        input_bar.setSpacing(10)
        
        self.btn_mic = QPushButton("🎙️")
        self.btn_mic.setToolTip("Parler à Pixel")
        self.btn_mic.setFixedSize(44, 44)
        self.btn_mic.clicked.connect(self.toggle_microphone)
        input_bar.addWidget(self.btn_mic)
        
        self.input_field = QLineEdit()
        self.input_field.setPlaceholderText("Écrivez un message ou parlez...")
        self.input_field.setFixedHeight(44)
        self.input_field.returnPressed.connect(self.send_chat_message)
        input_bar.addWidget(self.input_field)
        
        self.btn_send = QPushButton("⚡")
        self.btn_send.setFixedSize(44, 44)
        self.btn_send.clicked.connect(self.send_chat_message)
        input_bar.addWidget(self.btn_send)
        
        chat_tab_layout.addLayout(input_bar)
        self.tabs.addTab(chat_tab, "💬 Dialogue")
        
        # Tab 2: Cerveau & Persona
        brain_tab = QWidget()
        brain_layout = QVBoxLayout(brain_tab)
        
        self.lbl_persona_title = QLabel("🎭 Identité (Persona)")
        self.lbl_persona_title.setStyleSheet("font-weight: bold; color: #a78bfa; margin-bottom:4px;")
        self.txt_persona = QTextEdit()
        self.txt_persona.setReadOnly(True)
        
        self.lbl_profile_title = QLabel("👤 Profil Utilisateur")
        self.lbl_profile_title.setStyleSheet("font-weight: bold; color: #a78bfa; margin-bottom:4px; margin-top:10px;")
        self.txt_profile = QTextEdit()
        self.txt_profile.setReadOnly(True)
        
        self.lbl_learnings_title = QLabel("💡 Apprentissages & Découvertes Web (LTM)")
        self.lbl_learnings_title.setStyleSheet("font-weight: bold; color: #a78bfa; margin-bottom:4px; margin-top:10px;")
        self.txt_learnings = QTextEdit()
        self.txt_learnings.setReadOnly(True)
        
        brain_layout.addWidget(self.lbl_persona_title)
        brain_layout.addWidget(self.txt_persona)
        brain_layout.addWidget(self.lbl_profile_title)
        brain_layout.addWidget(self.txt_profile)
        brain_layout.addWidget(self.lbl_learnings_title)
        brain_layout.addWidget(self.txt_learnings)
        self.tabs.addTab(brain_tab, "🎭 Cerveau")
        
        # Tab 3: Perceptions & Projet
        perc_tab = QWidget()
        perc_layout = QVBoxLayout(perc_tab)

        vision_header = QHBoxLayout()
        self.lbl_vision_title = QLabel("👁️ Perception Visuelle Locale (Webcam)")
        self.lbl_vision_title.setStyleSheet("font-weight: bold; color: #a78bfa; margin-bottom:4px;")
        vision_header.addWidget(self.lbl_vision_title)
        vision_header.addStretch()

        self.lbl_camera_status = QLabel("● Actif")
        self.lbl_camera_status.setStyleSheet("color: #10b981; font-weight: bold; margin-right: 8px;")
        vision_header.addWidget(self.lbl_camera_status)

        self.btn_toggle_camera = QPushButton("Éteindre la caméra")
        self.btn_toggle_camera.clicked.connect(self.toggle_camera_from_perceptions)
        vision_header.addWidget(self.btn_toggle_camera)

        self.txt_vision = QTextEdit()
        self.txt_vision.setReadOnly(True)
        
        self.lbl_proj_title = QLabel("📌 Projet Actif")
        self.lbl_proj_title.setStyleSheet("font-weight: bold; color: #a78bfa; margin-bottom:4px; margin-top:10px;")
        
        self.proj_card = QFrame()
        self.proj_card.setObjectName("survieBlock")
        card_layout = QVBoxLayout(self.proj_card)
        self.lbl_proj_name = QLabel("Projet: --")
        self.lbl_proj_name.setStyleSheet("font-weight: bold; font-size: 1.1em; color: #60a5fa;")
        self.lbl_proj_goal = QLabel("Objectif: --")
        self.lbl_proj_step = QLabel("Étape Actuelle: --")
        self.lbl_proj_step.setStyleSheet("color: #f59e0b; font-weight: bold;")
        self.txt_proj_milestones = QTextEdit()
        self.txt_proj_milestones.setReadOnly(True)
        
        card_layout.addWidget(self.lbl_proj_name)
        card_layout.addWidget(self.lbl_proj_goal)
        card_layout.addWidget(self.lbl_proj_step)
        card_layout.addWidget(QLabel("Jalons du projet :"))
        card_layout.addWidget(self.txt_proj_milestones)
        
        perc_layout.addLayout(vision_header)
        perc_layout.addWidget(self.txt_vision)
        perc_layout.addWidget(self.lbl_proj_title)
        perc_layout.addWidget(self.proj_card)
        self.tabs.addTab(perc_tab, "👁️ Perceptions")
        
        # Tab 4: Tasks Dashboard
        tasks_tab = QWidget()
        tasks_layout = QVBoxLayout(tasks_tab)
        
        # Top bar with clean action
        task_header = QHBoxLayout()
        task_header.addWidget(QLabel("⏳ Gestionnaire de Tâches Asynchrones"))
        task_header.addStretch()
        btn_clear_tasks = QPushButton("Nettoyer l'historique")
        btn_clear_tasks.setStyleSheet("background: rgba(239, 68, 68, 0.2); border: 1px solid #ef4444;")
        btn_clear_tasks.clicked.connect(self.clear_tasks_history)
        task_header.addWidget(btn_clear_tasks)
        tasks_layout.addLayout(task_header)
        
        # Active Task
        tasks_layout.addWidget(QLabel("⚡ Tâche En cours :"))
        self.lbl_active_task = QLabel("Aucune tâche active")
        self.lbl_active_task.setStyleSheet("font-weight: bold; color: #60a5fa;")
        self.txt_task_logs = QTextEdit()
        self.txt_task_logs.setReadOnly(True)
        self.txt_task_logs.setMinimumHeight(220)
        self.txt_task_logs.setStyleSheet("""
            QTextEdit {
                background-color: #090d16;
                border: 1px solid rgba(255, 255, 255, 0.12);
                border-radius: 8px;
                padding: 10px;
                color: #38bdf8;
                font-family: monospace;
                font-size: 13px;
            }
        """)
        self.btn_cancel_task = QPushButton("Passer / Arrêter")
        self.btn_cancel_task.setEnabled(False)
        self.btn_cancel_task.clicked.connect(self.cancel_active_task)
        
        tasks_layout.addWidget(self.lbl_active_task)
        tasks_layout.addWidget(self.txt_task_logs)
        tasks_layout.addWidget(self.btn_cancel_task)
        
        # Pending queue
        tasks_layout.addWidget(QLabel("📋 File d'attente (Planifié) :"))
        self.txt_pending_tasks = QTextEdit()
        self.txt_pending_tasks.setReadOnly(True)
        self.txt_pending_tasks.setMaximumHeight(120)
        tasks_layout.addWidget(self.txt_pending_tasks)
        
        # Completed history
        tasks_layout.addWidget(QLabel("✅ Historique des Tâches :"))
        self.txt_completed_tasks = QTextEdit()
        self.txt_completed_tasks.setReadOnly(True)
        tasks_layout.addWidget(self.txt_completed_tasks)
        
        self.tabs.addTab(tasks_tab, "⏳ Tâches")
        
        # Tab 5: Configuration (Scrollable)
        config_scroll = QScrollArea()
        config_scroll.setWidgetResizable(True)
        config_scroll.setFrameShape(QFrame.Shape.NoFrame)
        config_tab = QWidget()
        config_layout = QVBoxLayout(config_tab)
        config_layout.setSpacing(12)
        config_scroll.setWidget(config_tab)
        
        # Voice Config Block
        voice_group = QFrame()
        voice_group.setObjectName("survieBlock")
        v_lay = QVBoxLayout(voice_group)
        v_lay.addWidget(QLabel("🗣️ PARAMÈTRES VOCAUX"))
        
        # Rate Slider
        sl_rate_lay = QHBoxLayout()
        sl_rate_lay.addWidget(QLabel("Vitesse :"))
        self.lbl_rate_val = QLabel("1.0x")
        sl_rate_lay.addStretch()
        sl_rate_lay.addWidget(self.lbl_rate_val)
        v_lay.addLayout(sl_rate_lay)
        
        self.slider_rate = QSlider(Qt.Orientation.Horizontal)
        self.slider_rate.setRange(6, 18)
        self.slider_rate.setValue(10)
        self.slider_rate.valueChanged.connect(self.update_voice_rate)
        v_lay.addWidget(self.slider_rate)
        
        # Pitch Slider
        sl_pitch_lay = QHBoxLayout()
        sl_pitch_lay.addWidget(QLabel("Tonalité (Pitch) :"))
        self.lbl_pitch_val = QLabel("1.0")
        sl_pitch_lay.addStretch()
        sl_pitch_lay.addWidget(self.lbl_pitch_val)
        v_lay.addLayout(sl_pitch_lay)
        
        self.slider_pitch = QSlider(Qt.Orientation.Horizontal)
        self.slider_pitch.setRange(6, 14)
        self.slider_pitch.setValue(10)
        self.slider_pitch.valueChanged.connect(self.update_voice_pitch)
        v_lay.addWidget(self.slider_pitch)
        
        # Dialogue Continu Checkbox
        self.chk_handsfree = QCheckBox("Dialogue Continu (Mains Libres)")
        self.chk_handsfree.setChecked(self.continuous_voice)
        self.chk_handsfree.stateChanged.connect(lambda state: self.set_handsfree(state == 2))
        v_lay.addWidget(self.chk_handsfree)

        # Moteur de Reconnaissance Vocale (STT)
        stt_lay = QHBoxLayout()
        stt_lay.addWidget(QLabel("Moteur STT :"))
        self.combo_stt = QComboBox()
        self.combo_stt.addItem("🌐 Navigateur Web (Google Speech Cloud)", "browser")
        self.combo_stt.addItem("🖥️ Whisper Local (Hors-ligne)", "local")
        self.combo_stt.currentIndexChanged.connect(self.update_stt_engine)
        stt_lay.addWidget(self.combo_stt)
        v_lay.addLayout(stt_lay)
        
        config_layout.addWidget(voice_group)

        # Speaker Signature Block (Phase 1)
        speaker_group = QFrame()
        speaker_group.setObjectName("survieBlock")
        sp_lay = QVBoxLayout(speaker_group)
        sp_lay.setSpacing(8)

        sp_head = QHBoxLayout()
        sp_head.addWidget(QLabel("🎙️ SIGNATURE VOCALE (PHASES 1 & 2 — CALIBRATION & SANS MOT-CLÉ)"))
        sp_head.addStretch()
        self.lbl_speaker_status = QLabel("Chargement…")
        self.lbl_speaker_status.setStyleSheet("color: #9ca3af; font-weight: bold;")
        sp_head.addWidget(self.lbl_speaker_status)
        sp_lay.addLayout(sp_head)

        self._speaker_prompts = [
            "Bonjour Pixel, vérifie les actualités et mes messages du matin.",
            "Lance une session de musique ou cherche un mix de 1983.",
            "Rappelle-moi ce que nous avions prévu pour ce week-end.",
            "Quel temps fait-il aujourd'hui et quelle heure est-il ?",
            "Fais une recherche rapide sur le web et résume-moi l'essentiel.",
            "Peux-tu baisser un peu le volume et mettre la suite en attente ?"
        ]
        self._speaker_prompt_idx = 0
        self.is_enrolling_speaker = False
        self.speaker_enroll_thread = None

        self.lbl_speaker_prompt = QLabel(f"Phrase suggérée : « {self._speaker_prompts[0]} »")
        self.lbl_speaker_prompt.setWordWrap(True)
        self.lbl_speaker_prompt.setStyleSheet("color: #e5e7eb; background: rgba(0,0,0,0.28); padding: 8px; border-radius: 6px;")
        sp_lay.addWidget(self.lbl_speaker_prompt)

        sp_btns = QHBoxLayout()
        self.btn_speaker_enroll = QPushButton("🎙️ Enregistrer un échantillon (3,5s)")
        self.btn_speaker_enroll.clicked.connect(self.start_speaker_enrollment)
        sp_btns.addWidget(self.btn_speaker_enroll)
        btn_speaker_clear = QPushButton("Réinitialiser")
        btn_speaker_clear.clicked.connect(self.clear_speaker_profile)
        sp_btns.addWidget(btn_speaker_clear)
        sp_lay.addLayout(sp_btns)

        sp_thresh_lay = QHBoxLayout()
        sp_thresh_lay.addWidget(QLabel("Seuil de similarité :"))
        self.slider_speaker_thresh = QSlider(Qt.Orientation.Horizontal)
        self.slider_speaker_thresh.setRange(40, 85)
        self.slider_speaker_thresh.setValue(60)
        self.lbl_speaker_thresh_val = QLabel("0.60")
        self.lbl_speaker_thresh_val.setStyleSheet("color: #60a5fa; font-weight: bold;")
        self.slider_speaker_thresh.valueChanged.connect(lambda v: self.lbl_speaker_thresh_val.setText(f"{v/100:.2f}"))
        self.slider_speaker_thresh.sliderReleased.connect(lambda: self.save_speaker_settings(threshold=self.slider_speaker_thresh.value() / 100.0))
        sp_thresh_lay.addWidget(self.slider_speaker_thresh)
        sp_thresh_lay.addWidget(self.lbl_speaker_thresh_val)
        sp_lay.addLayout(sp_thresh_lay)

        self.chk_speaker_nowake = QCheckBox("Activer la commande vocale SANS mot-clé « Pixel » (via ma signature vocale)")
        self.chk_speaker_nowake.setChecked(False)
        self.chk_speaker_nowake.setStyleSheet("color: #93c5fd; font-weight: bold;")
        self.chk_speaker_nowake.clicked.connect(
            lambda checked: self.save_speaker_settings(handsfree_no_wake=checked, observe_only=(not checked))
        )
        sp_lay.addWidget(self.chk_speaker_nowake)

        self.chk_speaker_observe = QCheckBox("Mode observation uniquement (Phase 1 : mesure les scores sans bloquer)")
        self.chk_speaker_observe.setChecked(True)
        self.chk_speaker_observe.clicked.connect(lambda checked: self.save_speaker_settings(observe_only=checked))
        sp_lay.addWidget(self.chk_speaker_observe)

        self.lbl_speaker_last = QLabel("Aucune mesure vocale récente.")
        self.lbl_speaker_last.setWordWrap(True)
        self.lbl_speaker_last.setStyleSheet("color: #9ca3af; font-size: 11px;")
        sp_lay.addWidget(self.lbl_speaker_last)

        config_layout.addWidget(speaker_group)

        # Camera Settings Block
        camera_group = QFrame()
        camera_group.setObjectName("survieBlock")
        c_lay = QVBoxLayout(camera_group)
        c_lay.setSpacing(8)
        c_lay.addWidget(QLabel("📷 CAMÉRA & PERCEPTION VISUELLE"))

        cam_row = QHBoxLayout()
        self.chk_camera_enabled = QCheckBox("Activer la caméra de Pixel (capture webcam et vision)")
        self.chk_camera_enabled.setChecked(True)
        self.chk_camera_enabled.clicked.connect(lambda checked: self.save_vision_settings(checked, show_popup=False))
        cam_row.addWidget(self.chk_camera_enabled)
        cam_row.addStretch()

        self.lbl_config_camera_state = QLabel("● Activée")
        self.lbl_config_camera_state.setStyleSheet("color: #10b981; font-weight: bold;")
        cam_row.addWidget(self.lbl_config_camera_state)
        c_lay.addLayout(cam_row)

        cam_hint = QLabel("Lorsque la caméra est éteinte, Pixel ne capture aucune image et n'interprète pas le noir.")
        cam_hint.setWordWrap(True)
        cam_hint.setStyleSheet("color: #9ca3af; font-size: 11px;")
        c_lay.addWidget(cam_hint)

        btn_save_camera = QPushButton("Enregistrer la configuration Caméra")
        btn_save_camera.clicked.connect(lambda: self.save_vision_settings(self.chk_camera_enabled.isChecked(), show_popup=True))
        c_lay.addWidget(btn_save_camera)

        config_layout.addWidget(camera_group)
        
        # LLM Engine Hot-Swap & Rollback Block (Qwen4-35B-A3B <-> Qwen3.5-9B)
        rollback_group = QFrame()
        rollback_group.setObjectName("survieBlock")
        rb_lay = QVBoxLayout(rollback_group)
        rb_lay.setSpacing(8)

        rb_header = QHBoxLayout()
        rb_header.addWidget(QLabel("⚡ MOTEUR LLM & ROLLBACK (QWEN4 ↔ QWEN3.5)"))
        self.lbl_llm_router_badge = QLabel("Chargement…")
        self.lbl_llm_router_badge.setStyleSheet("color: #6ee7b7; font-weight: bold;")
        rb_header.addWidget(self.lbl_llm_router_badge)
        rb_header.addStretch()
        btn_rb_refresh = QPushButton("🔄 Actualiser")
        btn_rb_refresh.clicked.connect(self.fetch_llm_router_status)
        rb_header.addWidget(btn_rb_refresh)
        rb_lay.addLayout(rb_header)

        self.lbl_llm_router_backends = QLabel("Qwen4-35B-A3B : … | Qwen3.5-9B : …")
        self.lbl_llm_router_backends.setStyleSheet("color: #cbd5e1; font-size: 12px;")
        rb_lay.addWidget(self.lbl_llm_router_backends)

        self.lbl_llm_router_mem = QLabel("VRAM : — | RAM : — | Circuit-Breaker : 0/3")
        self.lbl_llm_router_mem.setStyleSheet("color: #94a3b8; font-size: 11px;")
        rb_lay.addWidget(self.lbl_llm_router_mem)

        rb_actions = QHBoxLayout()
        self.btn_llm_router_switch = QPushButton("🚀 Activer Qwen4-35B-A3B")
        self.btn_llm_router_switch.clicked.connect(self.toggle_llm_router_profile)
        rb_actions.addWidget(self.btn_llm_router_switch)

        self.cb_llm_test_mode = QComboBox()
        self.cb_llm_test_mode.addItems(["Temps réel (off)", "Équilibré (medium)", "Analytique (high)"])
        rb_actions.addWidget(self.cb_llm_test_mode)

        self.btn_llm_router_test = QPushButton("🧪 Tester le modèle actif")
        self.btn_llm_router_test.clicked.connect(self.test_active_llm_model)
        rb_actions.addWidget(self.btn_llm_router_test)
        rb_lay.addLayout(rb_actions)

        self.lbl_llm_router_feedback = QLabel("")
        self.lbl_llm_router_feedback.setWordWrap(True)
        self.lbl_llm_router_feedback.setStyleSheet("color: #e2e8f0; font-size: 12px;")
        self.lbl_llm_router_feedback.setVisible(False)
        rb_lay.addWidget(self.lbl_llm_router_feedback)

        config_layout.addWidget(rollback_group)

        # LLM Settings Block
        llm_group = QFrame()
        llm_group.setObjectName("survieBlock")
        l_lay = QVBoxLayout(llm_group)
        l_lay.setSpacing(10)
        l_lay.addWidget(QLabel("🧠 PARAMÈTRES MULTI-LLM & 1MIN.AI"))

        self._provider_items = [
            "🚀 1min.AI (Multi-LLM : GPT-4.1, Claude, DeepSeek...)",
            "🖥️ Pixel dGPU (RTX 5060 :52625)",
            "⚡ Pixel Qwen4-35B-A3B (Hybride :52627)",
            "🖥️ Pixel iGPU (Radeon 890M :18081)",
            "🖥️ Ollama (port 11434)",
            "🖥️ LM Studio (port 1234)",
            "☁️ Google Gemini",
            "☁️ OpenAI",
            "☁️ Groq",
            "☁️ Anthropic"
        ]

        # 1min.AI API Key
        onemin_key_lay = QHBoxLayout()
        onemin_key_lay.addWidget(QLabel("🚀 Clé API 1min.AI (ONEMIN_API_KEY) :"))
        self.txt_onemin_key = QLineEdit()
        self.txt_onemin_key.setEchoMode(QLineEdit.EchoMode.Password)
        self.txt_onemin_key.setPlaceholderText("Clé API 1min.AI (https://api.1min.ai/openai/v1)...")
        onemin_key_lay.addWidget(self.txt_onemin_key)
        btn_refresh_models = QPushButton("🔄 Modèles 1min.AI")
        btn_refresh_models.clicked.connect(self.refresh_onemin_models_gui)
        onemin_key_lay.addWidget(btn_refresh_models)
        l_lay.addLayout(onemin_key_lay)

        # 1. Cerveau Principal (Chat)
        prov_lay = QHBoxLayout()
        prov_lay.addWidget(QLabel("💬 Cerveau Principal (Chat) :"))
        self.cb_provider = QComboBox()
        self.cb_provider.addItems(self._provider_items)
        self.cb_main_model = QComboBox()
        self.cb_main_model.setEditable(True)
        self.cb_provider.currentIndexChanged.connect(lambda: self._on_gui_provider_changed(self.cb_provider, self.cb_main_model))
        prov_lay.addWidget(self.cb_provider)
        prov_lay.addWidget(self.cb_main_model)
        l_lay.addLayout(prov_lay)

        # 2. Cerveau Publications (Rédaction d'Articles)
        pub_lay = QHBoxLayout()
        pub_lay.addWidget(QLabel("📰 Cerveau Publications (Articles) :"))
        self.cb_publish_provider = QComboBox()
        self.cb_publish_provider.addItems(self._provider_items)
        self.cb_publish_model = QComboBox()
        self.cb_publish_model.setEditable(True)
        self.cb_publish_provider.currentIndexChanged.connect(lambda: self._on_gui_provider_changed(self.cb_publish_provider, self.cb_publish_model))
        pub_lay.addWidget(self.cb_publish_provider)
        pub_lay.addWidget(self.cb_publish_model)
        l_lay.addLayout(pub_lay)

        # 3. Cerveau Relecture & Validation IA (Fact-Checker & Audit)
        rev_lay = QHBoxLayout()
        rev_lay.addWidget(QLabel("🔍 Relecture & Validation IA :"))
        self.cb_review_provider = QComboBox()
        self.cb_review_provider.addItems(self._provider_items)
        self.cb_review_model = QComboBox()
        self.cb_review_model.setEditable(True)
        self.cb_review_provider.currentIndexChanged.connect(lambda: self._on_gui_provider_changed(self.cb_review_provider, self.cb_review_model))
        rev_lay.addWidget(self.cb_review_provider)
        rev_lay.addWidget(self.cb_review_model)
        l_lay.addLayout(rev_lay)

        # 4. Cerveau Code (Création de Skills & Briques)
        code_lay = QHBoxLayout()
        code_lay.addWidget(QLabel("🛠️ Cerveau Code (Skills & Briques) :"))
        self.cb_code_provider = QComboBox()
        self.cb_code_provider.addItems(self._provider_items)
        self.cb_code_model = QComboBox()
        self.cb_code_model.setEditable(True)
        self.cb_code_provider.currentIndexChanged.connect(lambda: self._on_gui_provider_changed(self.cb_code_provider, self.cb_code_model))
        code_lay.addWidget(self.cb_code_provider)
        code_lay.addWidget(self.cb_code_model)
        l_lay.addLayout(code_lay)

        # Secondary Cloud API Key
        key_lay = QHBoxLayout()
        key_lay.addWidget(QLabel("🔑 Clé API Cloud secondaire (Gemini/Autre) :"))
        self.txt_api_key = QLineEdit()
        self.txt_api_key.setEchoMode(QLineEdit.EchoMode.Password)
        self.txt_api_key.setPlaceholderText("Clé API optionnelle pour Gemini / OpenAI / Groq...")
        key_lay.addWidget(self.txt_api_key)
        l_lay.addLayout(key_lay)

        btn_save_config = QPushButton("Enregistrer la configuration LLM")
        btn_save_config.clicked.connect(self.save_llm_settings)
        l_lay.addWidget(btn_save_config)

        config_layout.addWidget(llm_group)

        # Gmail Settings Block
        gmail_group = QFrame()
        gmail_group.setObjectName("survieBlock")
        g_lay = QVBoxLayout(gmail_group)
        g_lay.setSpacing(10)
        g_lay.addWidget(QLabel("📬 PARAMÈTRES GMAIL"))

        self.chk_gmail_enabled = QCheckBox("Activer la surveillance des e-mails Gmail")
        g_lay.addWidget(self.chk_gmail_enabled)

        email_lay = QHBoxLayout()
        email_lay.addWidget(QLabel("Adresse E-mail :"))
        self.txt_gmail_email = QLineEdit()
        self.txt_gmail_email.setPlaceholderText("votre.adresse@gmail.com")
        email_lay.addWidget(self.txt_gmail_email)
        g_lay.addLayout(email_lay)

        pass_lay = QHBoxLayout()
        pass_lay.addWidget(QLabel("Mot de passe d'application :"))
        self.txt_gmail_password = QLineEdit()
        self.txt_gmail_password.setEchoMode(QLineEdit.EchoMode.Password)
        self.txt_gmail_password.setPlaceholderText("Mot de passe à 16 caractères...")
        pass_lay.addWidget(self.txt_gmail_password)
        g_lay.addLayout(pass_lay)

        interval_lay = QHBoxLayout()
        interval_lay.addWidget(QLabel("Intervalle de vérification (minutes) :"))
        self.sb_gmail_interval = QComboBox()
        self.sb_gmail_interval.addItems(["1", "2", "5", "10", "15", "30", "60"])
        self.sb_gmail_interval.setCurrentText("2")
        interval_lay.addWidget(self.sb_gmail_interval)
        g_lay.addLayout(interval_lay)

        btn_save_gmail = QPushButton("Enregistrer la configuration Gmail")
        btn_save_gmail.clicked.connect(self.save_gmail_settings)
        g_lay.addWidget(btn_save_gmail)

        config_layout.addWidget(gmail_group)

        config_layout.addStretch()
        self.tabs.addTab(config_scroll, "⚙️ Configuration")
        
        # System Tray Icon Setup
        self.setup_tray_icon()
        
        # Set splitter sizes (sidebar 280px, tabs the rest)
        splitter.setSizes([280, 670])
        splitter.setCollapsible(0, False)
        splitter.setCollapsible(1, False)

    def setup_tray_icon(self):
        self.tray_icon = QSystemTrayIcon(self)
        # Use an available standard icon
        icon = QIcon.fromTheme("system-chat", QIcon.fromTheme("preferences-desktop-notification"))
        self.tray_icon.setIcon(icon)
        
        tray_menu = QMenu()
        show_action = QAction("Afficher Pixel", self)
        show_action.triggered.connect(self.showNormal)
        hide_action = QAction("Masquer Pixel", self)
        hide_action.triggered.connect(self.hide)
        exit_action = QAction("Quitter", self)
        exit_action.triggered.connect(self.close)
        
        tray_menu.addAction(show_action)
        tray_menu.addAction(hide_action)
        tray_menu.addSeparator()
        tray_menu.addAction(exit_action)
        
        self.tray_icon.setContextMenu(tray_menu)
        self.tray_icon.activated.connect(self.on_tray_icon_activated)
        self.tray_icon.show()

    def on_tray_icon_activated(self, reason):
        if reason == QSystemTrayIcon.ActivationReason.Trigger:
            if self.isVisible():
                self.hide()
            else:
                self.showNormal()
                self.raise_()
                self.activateWindow()

    def open_dj_studio(self):
        dj_url = f"{API_BASE}/dj"
        profile_dir = os.path.expanduser("~/.config/pixel-dj-chromium")
        os.makedirs(profile_dir, exist_ok=True)
        for browser in ("chromium", "google-chrome", "chromium-browser", "brave"):
            bpath = shutil.which(browser)
            if bpath:
                try:
                    subprocess.Popen(
                        [
                            bpath,
                            f"--user-data-dir={profile_dir}",
                            f"--app={dj_url}",
                            "--class=PixelMixGUI",
                            "--start-fullscreen",
                            "--start-maximized",
                            "--autoplay-policy=no-user-gesture-required",
                        ],
                        stdout=subprocess.DEVNULL,
                        stderr=subprocess.DEVNULL,
                        start_new_session=True,
                    )
                    return
                except Exception:
                    pass
        QDesktopServices.openUrl(QUrl(dj_url))

    def toggle_voice(self, checked):
        self.voice_enabled = checked
        if checked:
            self.btn_speaker.setText("🔊 Voix")
        else:
            self.btn_speaker.setText("🔇 Voix")
            self.stop_speaking()

    def set_handsfree(self, enabled):
        self.continuous_voice = enabled
        
        # Block signals to avoid infinite loops between button and checkbox
        if hasattr(self, "chk_handsfree"):
            self.chk_handsfree.blockSignals(True)
            self.chk_handsfree.setChecked(enabled)
            self.chk_handsfree.blockSignals(False)
            
        if hasattr(self, "btn_handsfree"):
            self.btn_handsfree.blockSignals(True)
            self.btn_handsfree.setChecked(enabled)
            if enabled:
                self.btn_handsfree.setText("🙌 Mains Libres [Actif]")
                self.btn_handsfree.setStyleSheet("background-color: rgba(124, 58, 237, 0.25); border: 1.5px solid #7c3aed; color: #c084fc; font-weight: bold;")
            else:
                self.btn_handsfree.setText("🙌 Mains Libres")
                self.btn_handsfree.setStyleSheet("")
            self.btn_handsfree.blockSignals(False)
            
        # Microphone state transition
        if enabled:
            if not self.is_recording and not self.is_speaking_session and not self.is_speaking_sentence:
                self.start_microphone_recording()
        else:
            if self.is_recording:
                self.stop_microphone_recording()

    def update_voice_rate(self, val):
        self.voice_rate = val / 10.0
        self.lbl_rate_val.setText(f"{self.voice_rate:.1f}x")

    def update_voice_pitch(self, val):
        self.voice_pitch = val / 10.0
        self.lbl_pitch_val.setText(f"{self.voice_pitch:.1f}")

    def update_stt_engine(self, idx):
        self.stt_engine = self.combo_stt.currentData()
        print(f"[GUI] Moteur STT sélectionné : {self.stt_engine}")

    def apply_qss(self):
        # Apply style matching web CSS
        qss = """
        QMainWindow {
            background-color: #0b0f19;
        }
        QWidget {
            color: #f3f4f6;
            font-family: 'Inter', 'Segoe UI', 'Outfit', sans-serif;
            font-size: 13px;
        }
        QFrame#sidebar {
            background-color: rgba(0, 0, 0, 0.25);
            border-right: 1px solid rgba(255, 255, 255, 0.08);
        }
        QFrame#survieBlock {
            background-color: rgba(0, 0, 0, 0.15);
            border: 1px solid rgba(255, 255, 255, 0.08);
            border-radius: 10px;
            padding: 12px;
        }
        QTextEdit#sysLogs {
            background-color: rgba(0, 0, 0, 0.4);
            border: 1px solid rgba(255, 255, 255, 0.08);
            border-radius: 8px;
            color: #a7f3d0;
            font-family: 'Courier New', monospace;
            font-size: 11px;
        }
        QTabWidget::pane {
            border: 1px solid rgba(255, 255, 255, 0.08);
            background-color: rgba(255, 255, 255, 0.01);
            border-radius: 12px;
        }
        QTabBar::tab {
            background-color: rgba(255, 255, 255, 0.03);
            border: 1px solid rgba(255, 255, 255, 0.06);
            padding: 10px 20px;
            border-top-left-radius: 8px;
            border-top-right-radius: 8px;
            margin-right: 4px;
            color: #9ca3af;
            font-weight: bold;
        }
        QTabBar::tab:selected {
            background-color: #7c3aed;
            color: white;
            border: 1px solid #7c3aed;
        }
        QTabBar::tab:hover {
            background-color: rgba(124, 58, 237, 0.2);
            color: white;
        }
        QPushButton {
            background-color: rgba(124, 58, 237, 0.2);
            border: 1px solid #7c3aed;
            border-radius: 8px;
            color: white;
            padding: 8px 16px;
            font-weight: bold;
        }
        QPushButton:hover {
            background-color: rgba(124, 58, 237, 0.4);
        }
        QPushButton:pressed {
            background-color: rgba(124, 58, 237, 0.6);
        }
        QLineEdit, QComboBox, QPlainTextEdit, QTextBrowser, QTextEdit {
            background-color: rgba(0, 0, 0, 0.35);
            border: 1px solid rgba(255, 255, 255, 0.08);
            border-radius: 8px;
            padding: 8px;
            color: #f3f4f6;
        }
        QLineEdit:focus, QComboBox:focus, QPlainTextEdit:focus, QTextBrowser:focus, QTextEdit:focus {
            border: 1px solid #7c3aed;
        }
        QScrollBar:vertical {
            border: none;
            background: transparent;
            width: 8px;
            margin: 0px;
        }
        QScrollBar::handle:vertical {
            background: rgba(255, 255, 255, 0.12);
            min-height: 20px;
            border-radius: 4px;
        }
        QScrollBar::handle:vertical:hover {
            background: #7c3aed;
        }
        QScrollBar::add-line:vertical, QScrollBar::sub-line:vertical {
            border: none;
            background: none;
        }
        """
        self.setStyleSheet(qss)

    # ── POLLING DATA FROM SERVER ──
    def poll_server_data(self):
        self.fetch_system_status()
        self.fetch_core_memory()
        self.fetch_ltm_learnings()
        self.fetch_active_project()

    def fetch_system_status(self):
        try:
            r = requests.get(f"{API_BASE}/api/system_status", timeout=2)
            if r.status_code == 200:
                data = r.json()
                
                # Render internet
                if data.get("internet_active"):
                    self.lbl_internet.setText("Internet: Actif")
                    self.lbl_internet.setStyleSheet("color: #10b981; font-weight: bold;")
                else:
                    self.lbl_internet.setText("Internet: Coupé")
                    self.lbl_internet.setStyleSheet("color: #ef4444; font-weight: bold;")
                    
                # Render RAM
                ram = data.get("ram_used_percent", 0.0)
                self.lbl_ram.setText(f"RAM: {ram:.1f} %")
                
                # Render CPU
                cpu = data.get("load_average_1", 0.0)
                cpus = data.get("num_cpus", 1)
                self.lbl_cpu.setText(f"CPU (1m): {cpu:.2f} / {cpus}")
                
                # Set Led color according to health
                health = data.get("health_status", "Excellent")
                if health == "Excellent":
                    self.status_led.setStyleSheet("background-color: #10b981; border-radius: 5px;")
                elif health == "Warning":
                    self.status_led.setStyleSheet("background-color: #f59e0b; border-radius: 5px;")
                else:
                    self.status_led.setStyleSheet("background-color: #ef4444; border-radius: 5px;")
                    
                # Render logs
                logs = data.get("logs", "")
                self.log_console.setPlainText(logs)
                # Auto-scroll logs to bottom
                self.log_console.moveCursor(QTextCursor.MoveOperation.End)
        except Exception as e:
            print(f"[GUI] Erreur fetch system status : {e}")

    def fetch_core_memory(self):
        try:
            r = requests.get(f"{API_BASE}/api/core_memory", timeout=2)
            if r.status_code == 200:
                data = r.json()
                self.txt_persona.setPlainText(data.get("agent_persona", ""))
                
                # User profile formatting
                profile = data.get("user_profile", {})
                static = profile.get("static", {})
                self.user_name = static.get('name', 'Marcelo')
                html = f"<strong>Nom:</strong> {self.user_name}<br>"
                html += f"<strong>Rôle:</strong> {static.get('role', 'Utilisateur')}"
                
                volatile = profile.get("volatile", {})
                if volatile:
                    html += "<br><br><strong>État Actuel:</strong><br>"
                    for k, v in volatile.items():
                        if k == "Dernière vision":
                            self.txt_vision.setPlainText(v)
                            continue
                        html += f"&bull; <em>{k}</em>: {v}<br>"
                
                dynamic_goals = data.get("dynamic_goals", [])
                if dynamic_goals:
                    active_goals = [g for g in dynamic_goals if g.get("status") == "active"]
                    if active_goals:
                        html += "<br><br><strong>🎯 Objectifs cognitifs :</strong><br>"
                        for goal in active_goals:
                            desc = goal.get("description", "")
                            priority = goal.get("priority", 0.0)
                            html += f"&bull; {desc} <em>(Priorité: {priority:.1f})</em><br>"

                self.txt_profile.setHtml(html)
        except Exception as e:
            print(f"[GUI] Erreur fetch core memory : {e}")

    def fetch_ltm_learnings(self):
        try:
            r = requests.get(f"{API_BASE}/api/ltm_learnings", timeout=2)
            if r.status_code == 200:
                memories = r.json()
                if not memories:
                    self.txt_learnings.setHtml("<span style='color:rgba(255,255,255,0.4);'>Aucun apprentissage enregistré.</span>")
                    return
                html = ""
                for m in memories:
                    # Parse timestamp
                    date_str = m.get("timestamp", "")[:16].replace("T", " ")
                    cat = m.get("category", "Technical")
                    badge_color = "#7c3aed"
                    if cat == "Project": badge_color = "#3b82f6"
                    elif cat == "Personal": badge_color = "#ec4899"
                    elif cat == "Decision": badge_color = "#ef4444"
                    
                    html += f"""
                    <div style='margin-bottom: 12px; border-bottom: 1px solid rgba(255,255,255,0.05); padding-bottom: 8px;'>
                        <div style='display: flex; justify-content: space-between;'>
                            <span style='color: rgba(255,255,255,0.4); font-size: 0.85em;'>{date_str}</span>
                            <span style='background: {badge_color}; color: white; padding: 1px 6px; border-radius: 4px; font-weight: 600; font-size: 0.8em;'>{cat}</span>
                        </div>
                        <strong style='color: #60a5fa; display: block; font-size: 0.95em; margin-top: 4px;'>{m.get('title', '')}</strong>
                        <span style='color: rgba(255,255,255,0.85); display:block; margin-top:2px;'>{m.get('action_summary', '')}</span>
                    </div>
                    """
                self.txt_learnings.setHtml(html)
        except Exception as e:
            print(f"[GUI] Erreur fetch learnings : {e}")

    def fetch_active_project(self):
        try:
            r = requests.get(f"{API_BASE}/api/project", timeout=2)
            if r.status_code == 404:
                self.lbl_proj_name.setText("Aucun projet actif")
                self.lbl_proj_goal.setText("")
                self.lbl_proj_step.setText("")
                self.txt_proj_milestones.setPlainText("")
                return
            if r.status_code == 200:
                proj = r.json()
                if not proj or proj.get("status") != "active":
                    self.lbl_proj_name.setText("Aucun projet actif")
                    return
                self.lbl_proj_name.setText(f"Projet: {proj.get('title', '--')}")
                self.lbl_proj_goal.setText(f"Objectif: {proj.get('goal', '--')}")
                
                current_step_desc = "--"
                steps_html = ""
                for s in proj.get("steps", []):
                    symbol = "⬜"
                    style = "color: rgba(255,255,255,0.6);"
                    if s.get("status") == "completed":
                        symbol = "✅"
                        style = "text-decoration: line-through; color: rgba(255,255,255,0.4);"
                    elif s.get("id") == proj.get("current_step_id") or s.get("status") == "active":
                        symbol = "🎯"
                        style = "color: #f59e0b; font-weight: bold;"
                        current_step_desc = s.get("description", "")
                        
                    steps_html += f"<div style='margin-bottom: 4px; {style}'>{symbol} {s.get('description', '')}</div>"
                    
                self.lbl_proj_step.setText(f"Étape Actuelle: {current_step_desc}")
                self.txt_proj_milestones.setHtml(steps_html)
        except Exception as e:
            print(f"[GUI] Erreur fetch project : {e}")

    def fetch_tasks(self):
        try:
            r = requests.get(f"{API_BASE}/api/tasks", timeout=1)
            if r.status_code == 200:
                tasks = r.json()
                
                active_html = "Aucune tâche en cours d'exécution."
                pending_html = "File d'attente vide."
                completed_html = "Aucun historique disponible."
                
                self.btn_cancel_task.setEnabled(False)
                self.active_task_id = None
                
                running_list = []
                pending_list = []
                completed_list = []
                
                for t in tasks:
                    status = t.get("status")
                    if status == "running":
                        running_list.append(t)
                    elif status == "pending":
                        pending_list.append(t)
                    else:
                        completed_list.append(t)
                        
                if running_list:
                    self.btn_cancel_task.setEnabled(True)
                    self.active_task_id = running_list[0].get("id")
                    active_html = ""
                    active_logs = ""
                    for r_task in running_list:
                        active_html += f"⚡ <strong>{r_task.get('name')}</strong> <i>(ID: {r_task.get('id')[:8]})</i><br>"
                        active_logs += f"=== Tâche : {r_task.get('name')} ===\n{r_task.get('log', 'Démarrage...')}\n\n"
                    self.lbl_active_task.setText(active_html)
                    self.txt_task_logs.setPlainText(active_logs.strip())
                    self.txt_task_logs.moveCursor(QTextCursor.MoveOperation.End)
                else:
                    self.btn_cancel_task.setEnabled(False)
                    self.active_task_id = None
                    self.lbl_active_task.setText("Aucune tâche en cours d'exécution.")
                    self.txt_task_logs.setPlainText("")
                    
                if pending_list:
                    p_text = ""
                    for p in pending_list:
                        p_text += f"• {p.get('name')} (Planifié)\n"
                    self.txt_pending_tasks.setPlainText(p_text)
                else:
                    self.txt_pending_tasks.setPlainText(pending_html)
                    
                if completed_list:
                    c_html = ""
                    # Show last 5 completed tasks reversed
                    for c in reversed(completed_list[-5:]):
                        status_color = "#10b981"
                        status_label = "Fini"
                        if c.get("status") == "failed":
                            status_color = "#ef4444"
                            status_label = f"Échoué: {c.get('error', '')}"
                        elif c.get("status") == "cancelled":
                            status_color = "#6b7280"
                            status_label = "Annulé"
                            
                        c_html += f"<div style='margin-bottom: 5px;'><strong>{c.get('name')}</strong> - <span style='color:{status_color};'>{status_label}</span></div>"
                    self.txt_completed_tasks.setHtml(c_html)
                else:
                    self.txt_completed_tasks.setHtml(completed_html)
        except Exception as e:
            print(f"[GUI] Erreur fetch tasks : {e}")

    def fetch_chat_history(self):
        try:
            r = requests.get(f"{API_BASE}/api/history", headers={"X-Pixel-Device": "pc"}, timeout=2)
            if r.status_code == 200:
                messages = r.json()
                self.chat_history_cache = []
                self.chat_display.clear()
                if not messages:
                    return
                # Render initial chat
                for msg in messages:
                    content = msg.get("content", "")
                    if "[Échange autonome avec Gemini]" in content or "[Échange avec Gemini]" in content:
                        continue
                    sender = "pixel" if msg.get("role") == "assistant" else "user"
                    self.append_chat_bubble(content, sender, msg.get("timestamp"))
        except Exception as e:
            print(f"[GUI] Erreur fetch history : {e}")

    # ── ACTIONS ──
    def trigger_force_sleep(self):
        self.btn_sleep.setEnabled(False)
        self.btn_sleep.setText("Consolidation en cours...")
        
        self._safe_stop_thread("sleep_thread", 1000)
        self.sleep_thread = SleepThread()
        self._track_thread(self.sleep_thread)
        self.sleep_thread.finished_signal.connect(self.handle_sleep_finished, Qt.ConnectionType.QueuedConnection)
        self.sleep_thread.start()
        
    def handle_sleep_finished(self):
        self.poll_server_data()
        self.btn_sleep.setEnabled(True)
        self.btn_sleep.setText("Forcer Sommeil (Sauvegarder)")

    def clear_tasks_history(self):
        try:
            requests.post(f"{API_BASE}/api/tasks/clear", timeout=2)
            self.fetch_tasks()
        except Exception as e:
            print(f"[GUI] Erreur clear tasks : {e}")

    def cancel_active_task(self):
        if hasattr(self, "active_task_id") and self.active_task_id:
            try:
                requests.post(f"{API_BASE}/api/tasks/cancel", json={"id": self.active_task_id}, timeout=2)
                self.fetch_tasks()
            except Exception as e:
                print(f"[GUI] Erreur cancel task : {e}")

    def _gui_provider_meta(self, label):
        mapping = {
            "🚀 1min.AI (Multi-LLM : GPT-4.1, Claude, DeepSeek...)": ("onemin", "https://api.1min.ai/openai/v1", True),
            "🖥️ Pixel dGPU (RTX 5060 :52625)": ("local-pixel", "http://127.0.0.1:52625/v1", False),
            "⚡ Pixel Qwen4-35B-A3B (Hybride :52627)": ("local-qwen4", "http://127.0.0.1:52627/v1", False),
            "🖥️ Pixel iGPU (Radeon 890M :18081)": ("local-igpu", "http://127.0.0.1:18081/v1", False),
            "🖥️ Ollama (port 11434)": ("local-ollama", "http://127.0.0.1:11434/v1", False),
            "🖥️ LM Studio (port 1234)": ("local-lm", "http://127.0.0.1:1234/v1", False),
            "☁️ Google Gemini": ("gemini", "https://generativelanguage.googleapis.com/v1beta/openai", True),
            "☁️ OpenAI": ("openai", "https://api.openai.com/v1", True),
            "☁️ Groq": ("groq", "https://api.groq.com/openai/v1", True),
            "☁️ Anthropic": ("anthropic", "https://api.anthropic.com/v1", True),
        }
        return mapping.get(label, ("local-pixel", "http://127.0.0.1:52625/v1", False))

    def _gui_label_from_url(self, url):
        u = (url or "").lower()
        if "1min.ai" in u:
            return "🚀 1min.AI (Multi-LLM : GPT-4.1, Claude, DeepSeek...)"
        if "generativelanguage.googleapis.com" in u:
            return "☁️ Google Gemini"
        if "api.openai.com" in u:
            return "☁️ OpenAI"
        if "api.groq.com" in u:
            return "☁️ Groq"
        if "api.anthropic.com" in u:
            return "☁️ Anthropic"
        if "52627" in u:
            return "⚡ Pixel Qwen4-35B-A3B (Hybride :52627)"
        if "18081" in u:
            return "🖥️ Pixel iGPU (Radeon 890M :18081)"
        if "11434" in u:
            return "🖥️ Ollama (port 11434)"
        if "1234" in u:
            return "🖥️ LM Studio (port 1234)"
        return "🖥️ Pixel dGPU (RTX 5060 :52625)"

    def _get_models_for_provider(self, prov_id):
        if prov_id == "onemin":
            if getattr(self, "_cached_onemin_models", None):
                return self._cached_onemin_models
            try:
                key = self.txt_onemin_key.text().strip() if hasattr(self, "txt_onemin_key") else ""
                url = f"{API_BASE}/api/cloud-models?provider=onemin"
                if key:
                    url += f"&api_key={urllib.parse.quote(key)}"
                r = requests.get(url, timeout=4)
                if r.status_code == 200:
                    models = r.json().get("models", [])
                    if models:
                        self._cached_onemin_models = models
                        return models
            except Exception:
                pass
            return [
                "gpt-4.1-mini", "gpt-4.1", "gpt-4.1-nano", "gpt-4o", "gpt-4o-mini",
                "o3-mini", "o1-mini", "claude-3-7-sonnet-20250219", "claude-3-5-sonnet-20241022",
                "claude-3-5-haiku-20241022", "deepseek-chat", "deepseek-r1",
                "gemini-2.5-pro", "gemini-2.5-flash", "gemini-2.0-flash",
                "mistral-large-latest", "codestral-latest", "qwen-2.5-coder-32b-instruct",
                "llama-3.3-70b-instruct", "grok-2-latest"
            ]
        if prov_id == "gemini":
            return ["gemini-3.5-flash", "gemini-3.5-flash-lite", "gemini-2.5-pro", "gemini-2.5-flash", "gemini-2.0-flash"]
        if prov_id == "openai":
            return ["gpt-4.1", "gpt-4.1-mini", "gpt-4o", "gpt-4o-mini"]
        if prov_id == "groq":
            return ["llama-3.3-70b-versatile", "llama-3.1-8b-instant", "mixtral-8x7b-32768"]
        if prov_id == "anthropic":
            return ["claude-3-7-sonnet-20250219", "claude-3-5-sonnet-20241022", "claude-3-5-haiku-20241022"]

        if prov_id == "local-qwen4":
            models = ["qwen4-35b-a3b"]
            try:
                r = requests.get(f"{API_BASE}/api/local-models?provider=local-qwen4", timeout=2)
                if r.status_code == 200:
                    for m in r.json().get("models", []):
                        if m and not m.startswith("d3:") and not m.lower().startswith("qwen3") and m not in models:
                            models.append(m)
            except Exception:
                pass
            return models

        if prov_id in ("local-pixel", "local-igpu"):
            models = ["qwen3.5:9b"]
            try:
                r = requests.get(f"{API_BASE}/api/local-models?provider={prov_id}", timeout=2)
                if r.status_code == 200:
                    for m in r.json().get("models", []):
                        if m and not m.startswith("d3:") and "qwen4" not in m.lower() and m not in models:
                            models.append(m)
            except Exception:
                pass
            return models

        loc = []
        try:
            r = requests.get(f"{API_BASE}/api/local-models?provider={prov_id}", timeout=2)
            if r.status_code == 200:
                loc = [m for m in r.json().get("models", []) if m and not m.startswith("d3:")]
        except Exception:
            loc = []
        if not loc:
            loc = ["qwen4-35b-a3b", "qwen3.5:9b"]
        return loc

    def _on_gui_provider_changed(self, cb_prov, cb_model, target_model=None):
        prov_id, _, _ = self._gui_provider_meta(cb_prov.currentText())
        models = self._get_models_for_provider(prov_id)
        current = target_model if target_model is not None else cb_model.currentText().strip()
        # Nettoyer les modèles incohérents (ex. d3:edge ou qwen3.5 sur Qwen4)
        if prov_id == "local-qwen4" and current and (current.startswith("d3:") or current.lower().startswith("qwen3")):
            current = "qwen4-35b-a3b"
        elif prov_id in ("local-pixel", "local-igpu") and current and (current.startswith("d3:") or "qwen4" in current.lower()):
            current = "qwen3.5:9b"
        cb_model.blockSignals(True)
        cb_model.clear()
        if target_model is not None and current and current not in models:
            cb_model.addItem(current)
        cb_model.addItems(models)
        if current and current in models:
            cb_model.setCurrentText(current)
        elif target_model is not None and current:
            cb_model.setCurrentText(current)
        elif models:
            default_mod = models[0]
            if prov_id == "onemin":
                if cb_model == getattr(self, "cb_code_model", None) and "qwen3.7-max" in models:
                    default_mod = "qwen3.7-max"
                elif cb_model == getattr(self, "cb_review_model", None) and "mistral-large-latest" in models:
                    default_mod = "mistral-large-latest"
                elif cb_model == getattr(self, "cb_publish_model", None) and "gpt-4.1" in models:
                    default_mod = "gpt-4.1"
                elif "gpt-4.1-mini" in models:
                    default_mod = "gpt-4.1-mini"
            cb_model.setCurrentText(default_mod)
        cb_model.blockSignals(False)

    def refresh_onemin_models_gui(self):
        self._cached_onemin_models = None
        models = self._get_models_for_provider("onemin")
        onemin_label = "🚀 1min.AI (Multi-LLM : GPT-4.1, Claude, DeepSeek...)"
        # Basculer automatiquement Publications, Validation IA et Code sur 1min.AI s'ils étaient encore sur un modèle local
        for cb_p, cb_m, def_mod in [
            (self.cb_publish_provider, self.cb_publish_model, "gpt-4.1"),
            (self.cb_review_provider, self.cb_review_model, "mistral-large-latest"),
            (self.cb_code_provider, self.cb_code_model, "qwen3.7-max"),
        ]:
            prov_id, _, _ = self._gui_provider_meta(cb_p.currentText())
            if prov_id != "onemin":
                cb_p.blockSignals(True)
                cb_p.setCurrentText(onemin_label)
                cb_p.blockSignals(False)
                self._on_gui_provider_changed(cb_p, cb_m, def_mod if def_mod in models else None)
            else:
                cur = cb_m.currentText().strip()
                self._on_gui_provider_changed(cb_p, cb_m, cur if cur in models else def_mod)

        # Mettre aussi à jour Cerveau Principal s'il est sur 1min.AI
        prov_id, _, _ = self._gui_provider_meta(self.cb_provider.currentText())
        if prov_id == "onemin":
            cur = self.cb_main_model.currentText().strip()
            self._on_gui_provider_changed(self.cb_provider, self.cb_main_model, cur if cur in models else "gpt-4.1-mini")

        QMessageBox.information(
            self,
            "Modèles 1min.AI",
            f"✅ {len(models)} modèles 1min.AI chargés !\n\n"
            f"• Publications : {self.cb_publish_model.currentText()}\n"
            f"• Relecture & Validation IA : {self.cb_review_model.currentText()}\n"
            f"• Code (Skills & Briques) : {self.cb_code_model.currentText()}\n\n"
            f"Cliquez sur les listes déroulantes à droite pour choisir parmi les {len(models)} modèles, puis sur 'Enregistrer la configuration LLM'."
        )

    def fetch_llm_settings(self):
        try:
            r = requests.get(f"{API_BASE}/api/llm_settings", timeout=3)
            if r.status_code == 200:
                s = r.json()
                self.txt_onemin_key.setText(s.get("onemin_api_key", ""))
                self.txt_api_key.setText(s.get("cloud_api_key", ""))

                active_mode = s.get("active_mode", "local")
                main_url = s.get("cloud_base_url", "") if active_mode == "cloud" else s.get("local_base_url", "")
                main_mod = s.get("cloud_model", "") if active_mode == "cloud" else s.get("local_model", "")

                pub_url = s.get("publish_base_url", "https://api.1min.ai/openai/v1")
                pub_mod = s.get("publish_model", "gpt-4.1-mini")
                rev_url = s.get("review_base_url", "https://api.1min.ai/openai/v1")
                rev_mod = s.get("review_model", "gpt-4.1-mini")
                code_url = s.get("code_base_url", "http://127.0.0.1:52625/v1")
                code_mod = s.get("code_model", "qwen3.5:9b")

                for cb_p, cb_m, u, m in [
                    (self.cb_provider, self.cb_main_model, main_url, main_mod),
                    (self.cb_publish_provider, self.cb_publish_model, pub_url, pub_mod),
                    (self.cb_review_provider, self.cb_review_model, rev_url, rev_mod),
                    (self.cb_code_provider, self.cb_code_model, code_url, code_mod),
                ]:
                    cb_p.blockSignals(True)
                    cb_p.setCurrentText(self._gui_label_from_url(u))
                    cb_p.blockSignals(False)
                    self._on_gui_provider_changed(cb_p, cb_m, m)
        except Exception as e:
            print(f"[GUI] Erreur fetch llm settings : {e}")
        self.fetch_llm_router_status()

    def _apply_llm_router_status(self, data):
        if not isinstance(data, dict):
            return
        self._llm_router_state = data
        active = data.get("active_profile", "qwen35-9b")
        is_qwen4 = active == "qwen4-35b-a3b"
        if hasattr(self, "lbl_llm_router_badge"):
            self.lbl_llm_router_badge.setText("● ACTIF : Qwen4-35B-A3B" if is_qwen4 else "● ACTIF : Qwen3.5-9B")
            self.lbl_llm_router_badge.setStyleSheet(
                "color: #34d399; font-weight: bold;" if is_qwen4 else "color: #60a5fa; font-weight: bold;"
            )
        profs = data.get("profiles", {}) or {}
        p4 = profs.get("qwen4-35b-a3b", {}) or {}
        p35 = profs.get("qwen35-9b", {}) or {}
        if hasattr(self, "lbl_llm_router_backends"):
            self.lbl_llm_router_backends.setText(
                f"Qwen4-35B-A3B : {p4.get('status', 'offline')} ({p4.get('systemd_state', '-')})   |   "
                f"Qwen3.5-9B : {p35.get('status', 'offline')} ({p35.get('systemd_state', '-')})"
            )
        mem = data.get("memory", {}) or {}
        vram_txt = "n/d"
        if mem.get("vram_total_mb", 0) > 0:
            vram_txt = f"{mem['vram_used_mb']/1024:.2f}/{mem['vram_total_mb']/1024:.2f} Go ({mem.get('vram_percent', 0):.0f}%)"
        ram_txt = "n/d"
        if mem.get("ram_total_mb", 0) > 0:
            ram_txt = f"{mem['ram_used_mb']/1024:.1f}/{mem['ram_total_mb']/1024:.1f} Go ({mem.get('ram_percent', 0):.0f}%)"
        if hasattr(self, "lbl_llm_router_mem"):
            self.lbl_llm_router_mem.setText(
                f"VRAM : {vram_txt}  •  RAM : {ram_txt}  •  "
                f"Circuit-Breaker : {data.get('consecutive_failures', 0)}/{data.get('failure_threshold', 3)}"
            )
        if hasattr(self, "btn_llm_router_switch") and not getattr(self, "_llm_router_busy", False):
            self.btn_llm_router_switch.setEnabled(not data.get("switching", False))
            if is_qwen4:
                self.btn_llm_router_switch.setText("⏪ Revenir sur Qwen3.5-9B (Rollback)")
            else:
                self.btn_llm_router_switch.setText("🚀 Activer Qwen4-35B-A3B")

    def fetch_llm_router_status(self):
        try:
            r = requests.get(f"{API_BASE}/api/admin/llm/status", timeout=3)
            if r.status_code == 200:
                self._apply_llm_router_status(r.json())
        except Exception as e:
            print(f"[GUI] Erreur fetch llm router status : {e}")

    def toggle_llm_router_profile(self):
        if getattr(self, "_llm_router_busy", False):
            return
        current = (getattr(self, "_llm_router_state", None) or {}).get("active_profile", "qwen35-9b")
        target = "qwen35-9b" if current == "qwen4-35b-a3b" else "qwen4-35b-a3b"
        desc = (
            "Qwen4-35B-A3B (arrête Qwen3.5 pour libérer la VRAM/RAM avant chargement)"
            if target == "qwen4-35b-a3b"
            else "Qwen3.5-9B (Rollback — arrête Qwen4 pour libérer la RAM/VRAM)"
        )
        ans = QMessageBox.question(
            self,
            "Confirmer le basculement LLM",
            f"Basculer à chaud vers {desc} ?",
            QMessageBox.StandardButton.Yes | QMessageBox.StandardButton.No,
        )
        if ans != QMessageBox.StandardButton.Yes:
            return

        self._llm_router_busy = True
        self.btn_llm_router_switch.setEnabled(False)
        self.btn_llm_router_switch.setText("⏳ Basculement mémoire en cours…")
        self.lbl_llm_router_feedback.setVisible(True)
        self.lbl_llm_router_feedback.setStyleSheet("color: #fcd34d; font-size: 12px;")
        self.lbl_llm_router_feedback.setText(f"⏳ Arrêt de l'ancien moteur et chargement de {target}…")

        self._llm_switch_worker = LLMRouterActionWorker("/api/admin/llm/switch", {"profile": target}, timeout=160)
        self._llm_switch_worker.finished.connect(self._on_llm_switch_finished)
        self._llm_switch_worker.start()

    def _on_llm_switch_finished(self, ok, data, err):
        self._llm_router_busy = False
        if isinstance(data, dict) and data.get("state"):
            self._apply_llm_router_status(data["state"])
        else:
            self.fetch_llm_router_status()
        self.lbl_llm_router_feedback.setVisible(True)
        if ok:
            self.lbl_llm_router_feedback.setStyleSheet("color: #6ee7b7; font-size: 12px;")
            self.lbl_llm_router_feedback.setText(f"✅ Moteur basculé sur {data.get('active_profile')} (ancien modèle libéré).")
            self.fetch_llm_settings()
        else:
            self.lbl_llm_router_feedback.setStyleSheet("color: #fca5a5; font-size: 12px;")
            self.lbl_llm_router_feedback.setText(f"❌ Échec du basculement : {err}")

    def test_active_llm_model(self):
        if getattr(self, "_llm_test_busy", False):
            return
        self._llm_test_busy = True
        self.btn_llm_router_test.setEnabled(False)
        self.btn_llm_router_test.setText("⏳ Test en cours…")
        idx = self.cb_llm_test_mode.currentIndex()
        exec_profile = "analytical" if idx == 2 else ("balanced" if idx == 1 else "realtime")
        self.lbl_llm_router_feedback.setVisible(True)
        self.lbl_llm_router_feedback.setStyleSheet("color: #cbd5e1; font-size: 12px;")
        self.lbl_llm_router_feedback.setText(f"🧪 Envoi d'un prompt court ({exec_profile})…")

        self._llm_test_worker = LLMRouterActionWorker("/api/admin/llm/test", {"execution_profile": exec_profile}, timeout=95)
        self._llm_test_worker.finished.connect(self._on_llm_test_finished)
        self._llm_test_worker.start()

    def _on_llm_test_finished(self, ok, data, err):
        self._llm_test_busy = False
        self.btn_llm_router_test.setEnabled(True)
        self.btn_llm_router_test.setText("🧪 Tester le modèle actif")
        self.lbl_llm_router_feedback.setVisible(True)
        if ok:
            tps = float(data.get("tokens_per_sec", 0.0))
            msg = f"✅ [{data.get('profile')} | {data.get('execution_profile')}] {data.get('duration_ms')} ms • {data.get('completion_tokens')} tok • {tps:.1f} tok/s\nRéponse : {data.get('reply', '')}"
            if data.get("reasoning_preview"):
                msg += f"\n(Raisonnement isolé : {data['reasoning_preview']})"
            self.lbl_llm_router_feedback.setStyleSheet("color: #6ee7b7; font-size: 12px;")
            self.lbl_llm_router_feedback.setText(msg)
            self.fetch_llm_router_status()
        else:
            self.lbl_llm_router_feedback.setStyleSheet("color: #fca5a5; font-size: 12px;")
            self.lbl_llm_router_feedback.setText(f"❌ Échec du test : {err}")

    def save_llm_settings(self):
        main_id, main_url, is_main_cloud = self._gui_provider_meta(self.cb_provider.currentText())
        _, pub_url, _ = self._gui_provider_meta(self.cb_publish_provider.currentText())
        _, rev_url, _ = self._gui_provider_meta(self.cb_review_provider.currentText())
        _, code_url, _ = self._gui_provider_meta(self.cb_code_provider.currentText())

        main_mod = self.cb_main_model.currentText().strip() or "qwen3.5:9b"
        pub_mod = self.cb_publish_model.currentText().strip() or "gpt-4.1-mini"
        rev_mod = self.cb_review_model.currentText().strip() or "gpt-4.1-mini"
        code_mod = self.cb_code_model.currentText().strip() or "qwen3.5:9b"

        active_mode = "cloud" if is_main_cloud else "local"
        local_url = "http://127.0.0.1:52625/v1" if is_main_cloud else main_url
        cloud_url = main_url if is_main_cloud else "https://api.1min.ai/openai/v1"

        payload = {
            "active_mode": active_mode,
            "onemin_api_key": self.txt_onemin_key.text().strip(),
            "cloud_api_key": self.txt_api_key.text().strip(),
            "cloud_base_url": cloud_url,
            "cloud_model": main_mod if is_main_cloud else "gpt-4.1-mini",
            "local_base_url": local_url,
            "local_model": "qwen3.5:9b" if is_main_cloud else main_mod,
            "publish_base_url": pub_url,
            "publish_model": pub_mod,
            "review_base_url": rev_url,
            "review_model": rev_mod,
            "code_base_url": code_url,
            "code_model": code_mod,
        }

        try:
            r = requests.post(f"{API_BASE}/api/llm_settings", json=payload, timeout=5)
            if r.status_code == 200:
                QMessageBox.information(self, "Succès", "Configuration Multi-LLM & 1min.AI enregistrée !")
                self.poll_server_data()
            else:
                QMessageBox.warning(self, "Erreur", f"Erreur de sauvegarde : {r.text}")
        except Exception as e:
            QMessageBox.critical(self, "Erreur Réseau", str(e))

    def fetch_gmail_settings(self):
        try:
            r = requests.get(f"{API_BASE}/api/gmail_settings", timeout=2)
            if r.status_code == 200:
                data = r.json()
                self.chk_gmail_enabled.setChecked(data.get("enabled", False))
                self.txt_gmail_email.setText(data.get("email", ""))
                self.txt_gmail_password.setText(data.get("app_password", ""))
                self.sb_gmail_interval.setCurrentText(str(data.get("check_interval_mins", 2)))
        except Exception as e:
            print(f"[GUI] Erreur fetch gmail settings : {e}")

    def save_gmail_settings(self):
        try:
            interval = int(self.sb_gmail_interval.currentText())
        except ValueError:
            interval = 2
            
        payload = {
            "enabled": self.chk_gmail_enabled.isChecked(),
            "email": self.txt_gmail_email.text().strip(),
            "app_password": self.txt_gmail_password.text().strip(),
            "check_interval_mins": interval
        }
        try:
            r = requests.post(f"{API_BASE}/api/gmail_settings", json=payload, timeout=5)
            if r.status_code == 200:
                QMessageBox.information(self, "Succès", "Configuration Gmail enregistrée !")
            else:
                QMessageBox.warning(self, "Erreur", f"Erreur de sauvegarde : {r.text}")
        except Exception as e:
            QMessageBox.critical(self, "Erreur Réseau", str(e))

    def _apply_camera_ui_state(self, enabled: bool):
        enabled = bool(enabled)
        if hasattr(self, "chk_camera_enabled"):
            self.chk_camera_enabled.setChecked(enabled)
        if hasattr(self, "lbl_config_camera_state"):
            if enabled:
                self.lbl_config_camera_state.setText("● Activée")
                self.lbl_config_camera_state.setStyleSheet("color: #10b981; font-weight: bold;")
            else:
                self.lbl_config_camera_state.setText("○ Éteinte")
                self.lbl_config_camera_state.setStyleSheet("color: #f87171; font-weight: bold;")
        if hasattr(self, "lbl_camera_status"):
            if enabled:
                self.lbl_camera_status.setText("● Actif")
                self.lbl_camera_status.setStyleSheet("color: #10b981; font-weight: bold; margin-right: 8px;")
            else:
                self.lbl_camera_status.setText("○ Éteinte")
                self.lbl_camera_status.setStyleSheet("color: #f87171; font-weight: bold; margin-right: 8px;")
        if hasattr(self, "btn_toggle_camera"):
            self.btn_toggle_camera.setText("Éteindre la caméra" if enabled else "Allumer la caméra")

    def fetch_vision_settings(self):
        try:
            r = requests.get(f"{API_BASE}/api/vision_settings", timeout=2)
            if r.status_code == 200:
                data = r.json()
                self._apply_camera_ui_state(data.get("camera_enabled", True))
        except Exception as e:
            print(f"[GUI] Erreur fetch vision settings : {e}")

    def save_vision_settings(self, enabled: bool, show_popup: bool = True):
        enabled = bool(enabled)
        try:
            r = requests.post(f"{API_BASE}/api/vision_settings", json={"camera_enabled": enabled}, timeout=5)
            if r.status_code == 200:
                self._apply_camera_ui_state(enabled)
                if not enabled and hasattr(self, "txt_vision"):
                    self.txt_vision.setPlainText("Caméra éteinte (désactivée dans la configuration).")
                if show_popup:
                    state_txt = "activée" if enabled else "éteinte"
                    QMessageBox.information(self, "Succès", f"Caméra de Pixel {state_txt} !")
            else:
                QMessageBox.warning(self, "Erreur", f"Erreur de sauvegarde caméra : {r.text}")
                self.fetch_vision_settings()
        except Exception as e:
            QMessageBox.critical(self, "Erreur Réseau", str(e))
            self.fetch_vision_settings()

    def toggle_camera_from_perceptions(self):
        current = self.chk_camera_enabled.isChecked() if hasattr(self, "chk_camera_enabled") else True
        self.save_vision_settings(not current, show_popup=False)

    # ── SPEAKER SIGNATURE (PHASES 1 & 2) ──
    def _passive_mic_placeholder(self) -> str:
        if getattr(self, "handsfree_no_wake", False):
            return "Parlez librement à Pixel (Signature vocale active)."
        return "Dites « Pixel » pour activer l'écoute."

    def _sync_handsfree_nowake(self, enabled: bool):
        self.handsfree_no_wake = bool(enabled)
        if hasattr(self, "chk_speaker_nowake"):
            self.chk_speaker_nowake.blockSignals(True)
            self.chk_speaker_nowake.setChecked(self.handsfree_no_wake)
            self.chk_speaker_nowake.blockSignals(False)
        if hasattr(self, "input_field") and self.continuous_voice and not getattr(self, "is_wake_active", False):
            cur = self.input_field.placeholderText()
            if cur in (
                "Dites « Pixel » pour activer l'écoute.",
                "Parlez librement à Pixel (Signature vocale active).",
                "",
            ):
                self.input_field.setPlaceholderText(self._passive_mic_placeholder())

    def _apply_speaker_status(self, st: dict, preserve_last: bool = False):
        if not hasattr(self, "lbl_speaker_status"):
            return
        avail = bool(st.get("available", False))
        enrolled = bool(st.get("enrolled", False))
        count = int(st.get("sample_count", 0))
        if not avail:
            self.lbl_speaker_status.setText("○ Worker ONNX arrêté")
            self.lbl_speaker_status.setStyleSheet("color: #f87171; font-weight: bold;")
        elif enrolled:
            self.lbl_speaker_status.setText(f"● Prêt · {count} échantillon(s)")
            self.lbl_speaker_status.setStyleSheet("color: #10b981; font-weight: bold;")
        else:
            self.lbl_speaker_status.setText("● Prêt · Non enrôlé")
            self.lbl_speaker_status.setStyleSheet("color: #fbbf24; font-weight: bold;")

        if hasattr(self, "slider_speaker_thresh") and isinstance(st.get("threshold"), (int, float)):
            val = max(40, min(85, int(round(st["threshold"] * 100))))
            self.slider_speaker_thresh.blockSignals(True)
            self.slider_speaker_thresh.setValue(val)
            self.slider_speaker_thresh.blockSignals(False)
            self.lbl_speaker_thresh_val.setText(f"{val/100:.2f}")

        if isinstance(st.get("handsfree_no_wake"), bool):
            self._sync_handsfree_nowake(st["handsfree_no_wake"])

        if hasattr(self, "chk_speaker_observe") and isinstance(st.get("observe_only"), bool):
            self.chk_speaker_observe.blockSignals(True)
            self.chk_speaker_observe.setChecked(st["observe_only"])
            self.chk_speaker_observe.blockSignals(False)

        last = st.get("last_match")
        if hasattr(self, "lbl_speaker_last") and not preserve_last:
            if not enrolled:
                self.lbl_speaker_last.setText("Enregistre 4-5 phrases sur le PC et 3-4 sur le smartphone pour calibrer.")
                self.lbl_speaker_last.setStyleSheet("color: #fbbf24; font-size: 11px;")
            elif isinstance(last, dict):
                score = float(last.get("score", 0.0))
                is_owner = bool(last.get("is_owner", False))
                reason = last.get("reason", "")
                hint = last.get("transcript_hint", "")
                hint_txt = f" · « {hint} »" if hint else ""
                state = "Voix reconnue ✅" if is_owner else f"Hors seuil ({reason})"
                self.lbl_speaker_last.setText(f"Dernier score : {score:.3f} ({state}){hint_txt}")
                self.lbl_speaker_last.setStyleSheet(f"color: {'#10b981' if is_owner else '#f87171'}; font-size: 11px;")

    def fetch_speaker_profile(self, preserve_last: bool = False):
        try:
            r = requests.get(f"{API_BASE}/api/voice/speaker/profile", timeout=3)
            if r.status_code == 200:
                self._apply_speaker_status(r.json(), preserve_last=preserve_last)
        except Exception as e:
            print(f"[GUI] Erreur fetch speaker profile : {e}")

    def save_speaker_settings(self, threshold=None, observe_only=None, handsfree_no_wake=None):
        payload = {}
        if threshold is not None:
            payload["threshold"] = float(threshold)
        if observe_only is not None:
            payload["observe_only"] = bool(observe_only)
        if handsfree_no_wake is not None:
            payload["handsfree_no_wake"] = bool(handsfree_no_wake)
        if not payload:
            return
        try:
            r = requests.post(f"{API_BASE}/api/voice/speaker/profile", json=payload, timeout=4)
            if r.status_code == 200:
                self._apply_speaker_status(r.json())
        except Exception as e:
            print(f"[GUI] Erreur save speaker settings : {e}")

    def clear_speaker_profile(self):
        try:
            r = requests.delete(f"{API_BASE}/api/voice/speaker/profile", timeout=4)
            if r.status_code == 200:
                self._apply_speaker_status(r.json())
                QMessageBox.information(self, "Signature Vocale", "Profil vocal réinitialisé.")
        except Exception as e:
            QMessageBox.critical(self, "Erreur Réseau", str(e))

    def start_speaker_enrollment(self):
        if self.is_enrolling_speaker:
            return
        self.is_enrolling_speaker = True
        self._speaker_resume_handsfree = bool(self.continuous_voice)
        if self.is_recording and hasattr(self, "record_thread") and self.record_thread:
            try:
                self.record_thread.should_stop = True
                self.record_thread.wait(500)
            except Exception:
                pass
            self.is_recording = False

        phrase = self._speaker_prompts[self._speaker_prompt_idx % len(self._speaker_prompts)]
        self.btn_speaker_enroll.setEnabled(False)
        self.btn_speaker_enroll.setText("🔴 Parlez maintenant (3,5s)…")

        self.speaker_enroll_thread = SpeakerEnrollThread(phrase, duration_sec=3.5)
        self._track_thread(self.speaker_enroll_thread)
        self.speaker_enroll_thread.finished_signal.connect(self._on_speaker_enroll_finished, Qt.ConnectionType.QueuedConnection)
        self.speaker_enroll_thread.start()

    def _on_speaker_enroll_finished(self, ok: bool, msg: str, payload: dict):
        self.is_enrolling_speaker = False
        self.btn_speaker_enroll.setEnabled(True)
        self.btn_speaker_enroll.setText("🎙️ Enregistrer un échantillon (3,5s)")
        if ok:
            self._speaker_prompt_idx += 1
            next_p = self._speaker_prompts[self._speaker_prompt_idx % len(self._speaker_prompts)]
            self.lbl_speaker_prompt.setText(f"Phrase suggérée : « {next_p} »")
            self.fetch_speaker_profile(preserve_last=True)
            cnt = payload.get("sample_count", 0)
            cons = float(payload.get("consistency_score", 1.0))
            self.lbl_speaker_last.setText(f"Échantillon #{cnt} enregistré (cohérence : {cons:.3f}).")
            self.lbl_speaker_last.setStyleSheet("color: #10b981; font-size: 11px;")
        else:
            QMessageBox.warning(self, "Échec Enrôlement", f"Impossible d'enrôler l'échantillon : {msg}")
        if getattr(self, "_speaker_resume_handsfree", False) and self.continuous_voice and not self.is_recording:
            QTimer.singleShot(250, self.start_microphone_recording)

    # ── AUDIO EARCON & MUSIC HELPERS ──
    def is_music_request(self, text: str) -> bool:
        if not text:
            return False
        clean = text.lower().strip()
        play_verbs = ["joue", "mets", "met", "lance", "écouter", "ecouter", "play", "musique", "chanson", "radio", "remix"]
        has_play = any(v in clean for v in play_verbs)
        is_question = any(clean.startswith(q) for q in ["qui", "quel", "quelle", "quels", "quelles", "est-ce", "existe", "combien", "pourquoi", "comment", "c'est quoi", "qu'est"])
        if is_question and not any(clean.startswith(p) for p in ["joue", "mets", "met", "lance", "play"]):
            return False
        return has_play

    def play_ack_sound(self):
        """Joue un carillon moderne et discret pour confirmer l'activation de l'écoute vocale."""
        try:
            # 1. Si une musique mpv est en cours de lecture, on la met en pause temporairement
            # pour que le bip retentisse clairement et que le micro capture la voix sans pollution
            if control_active_mpv(["set_property", "pause", True]):
                self.was_music_paused_by_wake = True
                print("[GUI] ⏸️ Musique mpv mise en pause pour l'écoute vocale.")

            sound_path = getattr(self, "ack_sound_path", None)
            if not sound_path or not os.path.exists(sound_path):
                sound_path = ensure_acknowledged_sound()
                self.ack_sound_path = sound_path

            for player in ["pw-play", "paplay", "aplay"]:
                if shutil.which(player):
                    subprocess.Popen([player, sound_path], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                    print(f"[GUI] 🔔 Bip moderne d'écoute déclenché via {player} : {sound_path}")
                    return

            if hasattr(self, 'ack_sound'):
                self.ack_sound.play()
                print(f"[GUI] 🔔 Bip moderne d'écoute déclenché via QSoundEffect")
        except Exception as e:
            print(f"[GUI] Erreur lecture carillon earcon : {e}")

    # ── DISCUSSION (CHAT) HANDLING ──
    def send_chat_message(self):
        msg = self.input_field.text().strip()
        if not msg:
            return
            
        self.last_sent_msg = msg
        # Cancel any active TTS playback
        self.stop_speaking()
        
        self.chat_failed = False
        self.input_field.clear()
        self.append_chat_bubble(msg, "user")
        
        # Prepare bubble for streaming response
        self.stream_accumulated = ""
        curr_time = format_timestamp()
        
        is_music = self.is_music_request(msg)
        status_text = "Lancement direct de la musique... 🎵" if is_music else "Pixel réfléchit..."
        
        self.chat_display.append(
            f'<table width="100%" border="0" cellspacing="0" cellpadding="0" style="margin-bottom: 14px; margin-top: 6px;">'
            f'<tr><td align="left">'
            f'<table border="0" cellspacing="0" cellpadding="0" style="background-color: #1e293b; border: 1px solid #0284c7; border-left: 4px solid #38bdf8; border-radius: 16px 16px 16px 4px;">'
            f'<tr><td style="padding: 12px 18px;">'
            f'<div style="color: #38bdf8; font-weight: 700; font-size: 0.8em; margin-bottom: 6px; text-transform: uppercase; letter-spacing: 0.5px;">'
            f'<span>✨ Pixel</span>'
            f'<span style="color: rgba(56, 189, 248, 0.6); font-weight: 400; font-size: 0.9em; margin-left: 8px;">{curr_time}</span>'
            f'</div>'
            f'<div style="color: #94a3b8; font-size: 14px;"><i>{status_text}</i></div>'
            f'</td></tr></table>'
            f'</td></tr></table>'
        )
        self.chat_display.moveCursor(QTextCursor.MoveOperation.End)
        
        # Start TTS stream session
        self.start_speech_session()
        
        # Disable input while responding
        self.input_field.setEnabled(False)
        self.btn_send.setEnabled(False)
        
        # Start streaming thread
        self._safe_stop_thread("chat_thread", 1000)
        self.chat_thread = ChatStreamThread(msg, getattr(self, 'user_name', 'Marcelo'))
        self._track_thread(self.chat_thread)
        self.chat_thread.bridge_received.connect(self.enqueue_bridge_phrase, Qt.ConnectionType.QueuedConnection)
        self.chat_thread.token_received.connect(self.handle_stream_chunk, Qt.ConnectionType.QueuedConnection)
        self.chat_thread.error_received.connect(self.handle_stream_error, Qt.ConnectionType.QueuedConnection)
        self.chat_thread.finished_stream.connect(self.handle_stream_finished, Qt.ConnectionType.QueuedConnection)
        self.chat_thread.start()

    def handle_stream_chunk(self, chunk):
        self.stream_accumulated += chunk
        
        # Update speaking queue chunk
        self.feed_chunk(chunk)
        
        # Format HTML using regex parser
        formatted_html = format_response_html(self.stream_accumulated)
        
        # Replace the temporary stream bubble content
        self.refresh_chat_display_with_active_stream(formatted_html)

    def handle_stream_error(self, err):
        self.chat_failed = True
        self.chat_display.append(
            f'<table width="100%" border="0" cellspacing="0" cellpadding="0" style="margin-bottom: 14px; margin-top: 6px;">'
            f'<tr><td align="left">'
            f'<table border="0" cellspacing="0" cellpadding="0" style="background-color: #450a0a; border: 1px solid #ef4444; border-left: 4px solid #f87171; border-radius: 16px 16px 16px 4px;">'
            f'<tr><td style="padding: 12px 18px;">'
            f'<div style="color: #f87171; font-weight: 700; font-size: 0.8em; margin-bottom: 6px; text-transform: uppercase;">⚠️ Erreur Système</div>'
            f'<div style="color: #fca5a5; font-size: 14px;">{err}</div>'
            f'</td></tr></table>'
            f'</td></tr></table>'
        )

    def handle_stream_finished(self):
        self.finalize_speech()
        self.input_field.setEnabled(True)
        self.btn_send.setEnabled(True)
        self.input_field.setFocus()
        
        # Save streamed response into chat history cache
        if hasattr(self, "stream_accumulated") and self.stream_accumulated:
            if not hasattr(self, "chat_history_cache"):
                self.chat_history_cache = []
            self.chat_history_cache.append((self.stream_accumulated, "pixel", format_timestamp()))
        else:
            # Si aucun token n'a été produit, rafraîchir pour retirer la bulle "Pixel réfléchit..."
            self.refresh_chat_display_from_cache()

        # Si la musique avait été mise en pause pour l'écoute vocale et que la réponse n'était pas un arrêt média
        if getattr(self, "was_music_paused_by_wake", False):
            self.was_music_paused_by_wake = False
            last_resp = getattr(self, "stream_accumulated", "").lower()
            last_msg = getattr(self, "last_sent_msg", "").lower()
            if not any(k in last_resp for k in ["arrêté", "arrete", "stop"]) and not any(k in last_msg for k in ["stop", "arrête", "arrete", "coupe"]) and not self.is_music_request(last_msg):
                control_active_mpv(["set_property", "pause", False])
            
        self.poll_server_data()

    def refresh_chat_display_from_cache(self):
        if not hasattr(self, "chat_history_cache"):
            self.chat_history_cache = []
            
        html = ""
        for item in self.chat_history_cache:
            msg = item[0]
            sender = item[1]
            ts = item[2] if len(item) > 2 else None
            html += self.build_bubble_html(msg, sender, ts)
            
        self.chat_display.setHtml(html)
        self.chat_display.moveCursor(QTextCursor.MoveOperation.End)

    def refresh_chat_display_with_active_stream(self, active_html):
        if not hasattr(self, "chat_history_cache"):
            self.chat_history_cache = []
            
        html = ""
        for item in self.chat_history_cache:
            msg = item[0]
            sender = item[1]
            ts = item[2] if len(item) > 2 else None
            html += self.build_bubble_html(msg, sender, ts)
            
        # Active stream bubble
        curr_ts = format_timestamp()
        html += f"""
        <table width="100%" border="0" cellspacing="0" cellpadding="0" style="margin-bottom: 14px; margin-top: 6px;">
          <tr>
            <td align="left">
              <table border="0" cellspacing="0" cellpadding="0" style="background-color: #1e293b; border: 1px solid #0284c7; border-left: 4px solid #38bdf8; border-radius: 16px 16px 16px 4px;">
                <tr>
                  <td style="padding: 12px 18px;">
                    <div style="color: #38bdf8; font-weight: 700; font-size: 0.8em; margin-bottom: 6px; text-transform: uppercase; letter-spacing: 0.5px;">
                      <span>✨ Pixel <i style="color: #94a3b8; font-weight: normal; font-size: 0.9em;">(Réponse en cours...)</i></span>
                      <span style="color: rgba(56, 189, 248, 0.6); font-weight: 400; font-size: 0.9em; margin-left: 8px;">{curr_ts}</span>
                    </div>
                    <div style="color: #f8fafc; font-size: 14px; line-height: 1.5;">{active_html}</div>
                  </td>
                </tr>
              </table>
            </td>
          </tr>
        </table>
        """
        self.chat_display.setHtml(html)
        self.chat_display.moveCursor(QTextCursor.MoveOperation.End)

    def append_chat_bubble(self, content, sender, timestamp=None):
        if "[Échange autonome avec Gemini]" in content or "[Échange avec Gemini]" in content:
            # Ne pas afficher les dialogues internes de Gemini dans le fil de discussion
            return

        if not hasattr(self, "chat_history_cache"):
            self.chat_history_cache = []
            
        ts_display = format_timestamp(timestamp)
        self.chat_history_cache.append((content, sender, ts_display))
        html_bubble = self.build_bubble_html(content, sender, ts_display)
        self.chat_display.append(html_bubble)
        self.chat_display.moveCursor(QTextCursor.MoveOperation.End)

    def build_bubble_html(self, content, sender, timestamp=None):
        user_name = getattr(self, 'user_name', 'Marcelo')
        ts_display = format_timestamp(timestamp)
        if sender == "user":
            formatted = parse_markdown(content)
            return f"""
            <table width="100%" border="0" cellspacing="0" cellpadding="0" style="margin-bottom: 12px; margin-top: 6px;">
              <tr>
                <td align="right">
                  <table border="0" cellspacing="0" cellpadding="0" style="background-color: #5b21b6; border: 1px solid #8b5cf6; border-radius: 16px 16px 4px 16px;">
                    <tr>
                      <td style="padding: 10px 16px;">
                        <div style="color: #ddd6fe; font-weight: 700; font-size: 0.78em; margin-bottom: 4px; text-align: right; text-transform: uppercase; letter-spacing: 0.5px;">
                          <span>👤 Vous ({user_name})</span>
                          <span style="color: rgba(221, 214, 254, 0.65); font-weight: 400; font-size: 0.9em; margin-left: 8px;">{ts_display}</span>
                        </div>
                        <div style="color: #ffffff; font-size: 14px; line-height: 1.5;">{formatted}</div>
                      </td>
                    </tr>
                  </table>
                </td>
              </tr>
            </table>
            """
        else:
            formatted = format_response_html(content)
            return f"""
            <table width="100%" border="0" cellspacing="0" cellpadding="0" style="margin-bottom: 14px; margin-top: 6px;">
              <tr>
                <td align="left">
                  <table border="0" cellspacing="0" cellpadding="0" style="background-color: #1e293b; border: 1px solid rgba(255, 255, 255, 0.1); border-left: 4px solid #10b981; border-radius: 16px 16px 16px 4px;">
                    <tr>
                      <td style="padding: 12px 18px;">
                        <div style="color: #34d399; font-weight: 700; font-size: 0.8em; margin-bottom: 6px; text-transform: uppercase; letter-spacing: 0.5px;">
                          <span>✨ Pixel</span>
                          <span style="color: rgba(255, 255, 255, 0.45); font-weight: 400; font-size: 0.9em; margin-left: 8px;">{ts_display}</span>
                        </div>
                        <div style="color: #f8fafc; font-size: 14px; line-height: 1.5;">{formatted}</div>
                      </td>
                    </tr>
                  </table>
                </td>
              </tr>
            </table>
            """

    def _summarize_task_failure_for_tts(self, text):
        """Résume vocalement les notifications d'échec de tâche ou de blocage de publication au lieu de lire tout le rapport."""
        user_name = getattr(self, "user_name", "Marcelo") or "Marcelo"
        lower = text.lower()

        # 1. Tâche de publication / rédaction / vérification d'article bloquée ou en échec
        if (
            "publication bloquée" in lower
            or "problème lors de la publication" in lower
            or "publication annulée" in lower
            or "publication refusée" in lower
            or "n'a pas été publié" in lower
            or "n'a pas pu être publié" in lower
            or "échec de la rédaction" in lower
            or "échec de la révision" in lower
            or "échec de la publication" in lower
            or "rejet par l'agent vérificateur" in lower
            or ("échec de la tâche" in lower and any(k in lower for k in ("publication", "article", "rédaction", "audit", "vérification")))
        ):
            return f"{user_name}, une tâche de publication est en échec. Il faudra vérifier plus tard."

        # 2. Problème de lecture musicale / mpv
        if (
            "erreur durant la lecture mpv" in lower
            or "impossible de démarrer mpv" in lower
            or "impossible de lancer la musique" in lower
            or "impossible de lancer la première musique" in lower
            or "mpv s'est arrêté avec une erreur" in lower
            or ("échec de la tâche" in lower and any(k in lower for k in ("lecture de", "radio auto", "mpv", "musique")))
        ):
            return f"{user_name}, il y a un problème avec la lecture mpv."

        # 3. Autre tâche en échec
        if (
            "échec de la tâche" in lower
            or "échec de l'exécution" in lower
            or "échec de l'audit" in lower
            or text.lstrip().startswith(("❌", "🛑"))
        ):
            return f"{user_name}, une tâche est en échec. Il faudra vérifier plus tard."

        return None

    def _clean_tts_sentence(self, sentence):
        """Nettoie le balisage et supprime les onomatopées humaines ('Hm', 'Hmm', 'Hum', 'Euh') pour garder un protocole d'assistant androïde."""
        sentence = re.sub(r'<thought>.*?</thought>', '', sentence, flags=re.DOTALL)
        sentence = re.sub(r'<[^>]+>', '', sentence)
        sentence = re.sub(r'\*\*|\*|`|###|##|#', '', sentence)
        sentence = re.sub(r'(?i)(?:^|(?<=\s))(?:h+m+|h+u+m+|e+u+h+)\b[\s,\.\!\?:;…]*', '', sentence)
        return sentence.strip()

    def handle_proactive_message(self, message):
        if message.startswith("VISION:"):
            desc = message[7:]
            self.txt_vision.setPlainText(desc)
            lower_desc = desc.lower()
            if "caméra éteinte" in lower_desc:
                self._apply_camera_ui_state(False)
            elif "caméra activée" in lower_desc:
                self._apply_camera_ui_state(True)
        elif message.startswith("AUDIO_STREAM:"):
            # Flux audio interne vers smartphone Android : ne pas afficher dans le chat PC ni synthétiser
            return
        elif "[Échange autonome avec Gemini]" in message or "[Échange avec Gemini]" in message:
            # Dialogue autonome conservé dans le flux intérieur : ne pas exposer dans le chat ni au TTS
            return
        else:
            stripped_msg = re.sub(r'[\s\.\!\?,:;…]+', '', message).lower()
            if stripped_msg in ("hm", "hmm", "hum", "euh", ""):
                return

            self.append_chat_bubble(message, "pixel")
            if self.voice_enabled:
                summary = self._summarize_task_failure_for_tts(message)
                tts_payload = summary if summary is not None else message
                now_ts = time.time()
                last_summary = getattr(self, "_last_tts_failure_summary", None)
                last_summary_ts = getattr(self, "_last_tts_failure_ts", 0.0)
                if summary is not None and summary == last_summary and (now_ts - last_summary_ts) < 10.0:
                    pass
                else:
                    if summary is not None:
                        self._last_tts_failure_summary = summary
                        self._last_tts_failure_ts = now_ts
                    self.start_speech_session()
                    self.feed_chunk(tts_payload)
                    self.finalize_speech()
                
            # Show system tray notification
            self.tray_icon.showMessage(
                "Pixel",
                message,
                QSystemTrayIcon.MessageIcon.Information,
                5000
            )

    # ── MICROPHONE / AUDIO RECORDING (STT) ──
    def _on_wake_active_timeout(self):
        print("[GUI] Délai d'inactivité après mot-clé 'Pixel' écoulé (25s). Retour en veille.")
        self.is_wake_active = False
        if getattr(self, "was_music_paused_by_wake", False):
            control_active_mpv(["set_property", "pause", False])
            self.was_music_paused_by_wake = False
        if self.continuous_voice:
            self.input_field.setPlaceholderText(self._passive_mic_placeholder())
            self.btn_mic.setText("🔴")
            self.btn_mic.setStyleSheet("background: rgba(239, 68, 68, 0.2); border: 2px solid #ef4444;")

    def toggle_microphone(self):
        if self.is_recording:
            self.stop_microphone_recording()
        else:
            self.play_ack_sound()
            self.start_microphone_recording()

    def start_microphone_recording(self):
        if self.is_recording or self.is_speaking_session or self.is_speaking_sentence or getattr(self, "is_enrolling_speaker", False):
            return
            
        self.is_recording = True
        if getattr(self, "is_wake_active", False):
            self.btn_mic.setText("🟢")
            self.btn_mic.setStyleSheet("background: rgba(34, 197, 94, 0.25); border: 2px solid #22c55e;")
            self.input_field.setPlaceholderText("Pixel vous écoute... Posez votre question.")
        else:
            self.btn_mic.setText("🔴")
            self.btn_mic.setStyleSheet("background: rgba(239, 68, 68, 0.2); border: 2px solid #ef4444;")
            self.input_field.setPlaceholderText(self._passive_mic_placeholder() if self.continuous_voice else "Pixel vous écoute... Cliquez sur 🔴 ou parlez.")
        
        # Start QThread-based recording with real-time silence detection
        self._safe_stop_thread("record_thread", 1000)
        self.record_thread = RecordReaderThread(
            is_handsfree=self.continuous_voice,
            is_wake_active=getattr(self, "is_wake_active", False),
            is_no_wake=getattr(self, "handsfree_no_wake", False)
        )
        self._track_thread(self.record_thread)
        self.record_thread.finished_signal.connect(self.handle_record_finished, Qt.ConnectionType.QueuedConnection)
        if not self.continuous_voice:
            self.record_thread.speech_started_signal.connect(self.handle_barge_in, Qt.ConnectionType.QueuedConnection)
        self.record_thread.start()

    def stop_microphone_recording(self):
        if not self.is_recording:
            return
            
        self.is_recording = False
        self.btn_mic.setText("🎙️")
        self.btn_mic.setStyleSheet("")
        self.input_field.setPlaceholderText("Écrivez un message ou parlez...")
        
        self._safe_stop_thread("record_thread", 1000)

    def handle_record_finished(self, wav_path):
        self.is_recording = False
        
        if wav_path and os.path.exists(wav_path):
            self.send_wav_for_transcription(wav_path)
        else:
            # Re-enable input if recording finished without audio (e.g. timeout / no speech)
            self.input_field.setEnabled(True)
            if getattr(self, "is_wake_active", False) and hasattr(self, "wake_active_timer") and self.wake_active_timer.isActive():
                # Cycle d'auto-refresh en écoute active : conserver l'état vert et relancer immédiatement parec
                self.btn_mic.setText("🟢")
                self.btn_mic.setStyleSheet("background: rgba(34, 197, 94, 0.25); border: 2px solid #22c55e;")
                self.input_field.setPlaceholderText("Pixel vous écoute... Posez votre question.")
                if self.continuous_voice:
                    QTimer.singleShot(50, self.start_microphone_recording)
            else:
                # Cycle d'auto-refresh en veille passive
                self.is_wake_active = False
                if hasattr(self, "wake_active_timer"):
                    self.wake_active_timer.stop()
                if self.continuous_voice:
                    self.btn_mic.setText("🔴")
                    self.btn_mic.setStyleSheet("background: rgba(239, 68, 68, 0.2); border: 2px solid #ef4444;")
                    self.input_field.setPlaceholderText(self._passive_mic_placeholder())
                    QTimer.singleShot(50, self.start_microphone_recording)
                else:
                    self.btn_mic.setText("🎙️")
                    self.btn_mic.setStyleSheet("")
                    self.input_field.setPlaceholderText("Écrivez un message ou parlez...")

    def send_wav_for_transcription(self, wav_path):
        self.input_field.setText("... (Pixel décode votre voix) ...")
        self.input_field.setEnabled(False)
        # Conserver l'indicateur vert si on est en écoute active pour rassurer l'utilisateur
        if getattr(self, "is_wake_active", False):
            self.btn_mic.setText("🟢")
            self.btn_mic.setStyleSheet("background: rgba(34, 197, 94, 0.25); border: 2px solid #22c55e;")
        else:
            self.btn_mic.setText("🎙️")
            self.btn_mic.setStyleSheet("")
        
        self._safe_stop_thread("transcribe_thread", 1000)
        force_speaker = bool(self.continuous_voice and getattr(self, "handsfree_no_wake", False))
        self.transcribe_thread = TranscribeThread(wav_path, engine=self.stt_engine, force_speaker_verify=force_speaker)
        self._track_thread(self.transcribe_thread)
        self.transcribe_thread.finished_signal.connect(self.handle_transcription_finished, Qt.ConnectionType.QueuedConnection)
        self.transcribe_thread.start()

    def handle_transcription_finished(self, text, meta=None):
        self.input_field.setEnabled(True)
        meta = meta or {}
        if isinstance(meta.get("handsfree_no_wake"), bool):
            self._sync_handsfree_nowake(meta["handsfree_no_wake"])
        if meta.get("speaker_available") and hasattr(self, "lbl_speaker_last") and "speaker_score" in meta:
            sc = float(meta.get("speaker_score", 0.0))
            ow = bool(meta.get("is_owner", False))
            rs = meta.get("speaker_reason", "")
            st_lbl = "Voix reconnue ✅" if ow else f"Hors seuil ({rs})"
            intent_lbl = f" · intent={meta.get('address_intent')}" if meta.get("address_intent") else ""
            self.lbl_speaker_last.setText(f"Dernier score : {sc:.3f} ({st_lbl}{intent_lbl})")
            self.lbl_speaker_last.setStyleSheet(f"color: {'#10b981' if ow else '#f87171'}; font-size: 11px;")
        if text:
            # 0. Arrêt d'urgence de la musique : toujours prioritaire même sans mot-clé
            clean_lower = text.lower().strip()
            if any(s in clean_lower for s in [
                "arrête la musique", "arrete la musique", "arrête la lecture", "arrete la lecture",
                "stop la musique", "coupe le son", "coupe la musique"
            ]):
                print(f"[GUI] 🛑 Arrêt d'urgence média reconnu sans mot-clé : '{text}'")
                self.play_ack_sound()
                self.is_wake_active = False
                if hasattr(self, "wake_active_timer"):
                    self.wake_active_timer.stop()
                self.input_field.setText("stop la musique")
                self.send_chat_message()
                return

            has_send_keyword = text.lower().rstrip('.,!?* ').endswith(('envoi', 'envoyer', 'envoie'))
            
            if self.continuous_voice:
                # 1. Si nous sommes déjà en écoute active (mot-clé 'Pixel' déjà validé)
                if getattr(self, "is_wake_active", False):
                    cleaned_text = re.sub(r'[\s,:\-\.\!\?]*(envoi|envoyer|envoie)[\s,:\-\.\!\?]*$', '', text, flags=re.IGNORECASE).strip()
                    cleaned_without_lead_wake = re.sub(r'^[\s,:\-\.\!\?]*' + WAKE_WORDS_CORE_PATTERN + r'\b[\s,:\-\.\!\?]*', '', cleaned_text, flags=re.IGNORECASE).strip()
                    
                    # Vérifier si c'est UNIQUEMENT une répétition du mot d'éveil
                    text_without_wake = re.sub(r'\b' + WAKE_WORDS_CORE_PATTERN + r'\b', '', cleaned_text, flags=re.IGNORECASE).strip()
                    if len(re.sub(r'[\s,\.\!\?:;…\-_]+', '', text_without_wake)) == 0:
                        # Répétition du mot-clé : relancer le bip et prolonger l'écoute active
                        print(f"[GUI] Répétition du mot-clé en écoute active : '{text}' → Prolongation")
                        self.play_ack_sound()
                        self.is_wake_active = True
                        self.wake_active_timer.start(45000)
                        self.input_field.setText("")
                        self.input_field.setPlaceholderText("Pixel vous écoute... Posez votre question.")
                        self.btn_mic.setText("🟢")
                        self.btn_mic.setStyleSheet("background: rgba(34, 197, 94, 0.25); border: 2px solid #22c55e;")
                        if not self.is_recording:
                            QTimer.singleShot(100, self.start_microphone_recording)
                        return

                    final_query = cleaned_without_lead_wake if cleaned_without_lead_wake else cleaned_text
                    if final_query:
                        print(f"[GUI] Demande vocale reçue en écoute active : '{final_query}'")
                        self.wake_active_timer.stop()
                        self.is_wake_active = False
                        self.input_field.setText(final_query)
                        self.send_chat_message()
                        return
                    else:
                        if not self.is_recording and not self.is_speaking_session and not self.is_speaking_sentence:
                            QTimer.singleShot(100, self.start_microphone_recording)
                        return

                # 2. En veille passive : Phase 2 (Signature vocale sans mot-clé) ou Phase 1 (Mot-clé "Pixel")
                wake_match = WAKE_WORDS_PATTERN.search(text)
                if self.handsfree_no_wake and "should_accept" in meta:
                    if not meta.get("should_accept", False):
                        print(
                            f"[GUI] Signature vocale / porte d'adresse refusée "
                            f"(intent={meta.get('address_intent')}, score={meta.get('speaker_score', 0):.3f}, "
                            f"reason={meta.get('speaker_reason')}) : '{text}'"
                        )
                        self.input_field.setText("")
                        self.input_field.setPlaceholderText(self._passive_mic_placeholder())
                        self.btn_mic.setText("🔴")
                        self.btn_mic.setStyleSheet("background: rgba(239, 68, 68, 0.2); border: 2px solid #ef4444;")
                        if not self.is_recording and not self.is_speaking_session and not self.is_speaking_sentence:
                            QTimer.singleShot(100, self.start_microphone_recording)
                        return

                    if not wake_match:
                        cleaned_text = re.sub(
                            r'[\s,:\-\.\!\?]*(envoi|envoyer|envoie)[\s,:\-\.\!\?]*$',
                            '',
                            text,
                            flags=re.IGNORECASE,
                        ).strip()
                        if cleaned_text:
                            print(f"[GUI] Commande sans mot-clé acceptée ({meta.get('address_intent')}) : '{cleaned_text}'")
                            self.play_ack_sound()
                            self.is_wake_active = False
                            if hasattr(self, "wake_active_timer"):
                                self.wake_active_timer.stop()
                            self.input_field.setText(cleaned_text)
                            self.send_chat_message()
                        elif not self.is_recording and not self.is_speaking_session and not self.is_speaking_sentence:
                            QTimer.singleShot(100, self.start_microphone_recording)
                        return

                if not wake_match:
                    print(f"[GUI] Mains-libres : transcription ignorée (absence du mot-clé 'Pixel') : '{text}'")
                    self.input_field.setText("")
                    self.input_field.setPlaceholderText(self._passive_mic_placeholder())
                    self.btn_mic.setText("🔴")
                    self.btn_mic.setStyleSheet("background: rgba(239, 68, 68, 0.2); border: 2px solid #ef4444;")
                    if not self.is_recording and not self.is_speaking_session and not self.is_speaking_sentence:
                        QTimer.singleShot(100, self.start_microphone_recording)
                    return

                after_wake = wake_match.group(2).strip()
                before_wake = re.sub(
                    r'^[\s,:\-\.\!\?]*(?:hey|ok|dis|salut|bonjour|bonsoir|coucou|dis-moi|alors|euh|bon)\b[\s,:\-\.\!\?]*',
                    '',
                    wake_match.group(1),
                    flags=re.IGNORECASE
                ).strip()
                cleaned_text = after_wake if after_wake else before_wake
                cleaned_text = re.sub(r'[\s,:\-\.\!\?]*(envoi|envoyer|envoie)[\s,:\-\.\!\?]*$', '', cleaned_text, flags=re.IGNORECASE).strip()

                text_without_wake = re.sub(r'\b' + WAKE_WORDS_CORE_PATTERN + r'\b', '', text, flags=re.IGNORECASE).strip()
                is_wake_only = len(re.sub(r'[\s,\.\!\?:;…\-_]+', '', text_without_wake)) == 0 or (not cleaned_text)

                if is_wake_only:
                    print(f"[GUI] Mot-clé d'éveil reconnu : '{text}' → Activation de l'écoute active (25s)")
                    self.play_ack_sound()
                    self.is_wake_active = True
                    self.wake_active_timer.start(45000)
                    self.input_field.setText("")
                    self.input_field.setPlaceholderText("Pixel vous écoute... Posez votre question.")
                    self.btn_mic.setText("🟢")
                    self.btn_mic.setStyleSheet("background: rgba(34, 197, 94, 0.25); border: 2px solid #22c55e;")
                    if not self.is_recording:
                        QTimer.singleShot(100, self.start_microphone_recording)
                else:
                    print(f"[GUI] Demande vocale avec mot-clé direct : '{cleaned_text}'")
                    self.play_ack_sound()
                    self.is_wake_active = False
                    if hasattr(self, "wake_active_timer"):
                        self.wake_active_timer.stop()
                    self.input_field.setText(cleaned_text)
                    self.send_chat_message()
            else:
                # Mode microphone manuel : supprimer mot-clé d'envoi éventuel
                cleaned_text = re.sub(r'[\s,:\-\.\!\?]*(envoi|envoyer|envoie)[\s,:\-\.\!\?]*$', '', text, flags=re.IGNORECASE).strip()
                self.input_field.setText(cleaned_text)
                if has_send_keyword:
                    self.send_chat_message()
        else:
            # Transcription vide ou inaudible
            if getattr(self, "is_wake_active", False) and hasattr(self, "wake_active_timer") and self.wake_active_timer.isActive():
                # L'utilisateur a marqué une pause naturelle en écoute active : NE PAS COUPER le mode actif !
                print("[GUI] Transcription vide en écoute active (pause naturelle). Maintien de l'écoute active.")
                self.input_field.setText("")
                self.input_field.setPlaceholderText("Pixel vous écoute... Posez votre question.")
                self.btn_mic.setText("🟢")
                self.btn_mic.setStyleSheet("background: rgba(34, 197, 94, 0.25); border: 2px solid #22c55e;")
                if self.continuous_voice and not self.is_recording and not self.is_speaking_session and not self.is_speaking_sentence:
                    QTimer.singleShot(100, self.start_microphone_recording)
            else:
                self.input_field.setText("")
                self.input_field.setPlaceholderText(self._passive_mic_placeholder() if self.continuous_voice else "Écrivez un message ou parlez...")
                self.is_wake_active = False
                if hasattr(self, "wake_active_timer"):
                    self.wake_active_timer.stop()
                if self.continuous_voice and not self.is_recording and not self.is_speaking_session and not self.is_speaking_sentence:
                    QTimer.singleShot(100, self.start_microphone_recording)

    # ── TTS ENGINE (PIPER/GO BACKEND) ──
    def start_speech_session(self):
        if self.is_recording:
            self.stop_microphone_recording()
        self.stop_speaking()
        self.is_speaking_session = True
        self.speech_queue = []
        self.speech_buffer = ""
        self.is_speaking_sentence = False
        self.is_stream_finished = False
        self.tts_thoughts_stopped = False
        if getattr(self, "was_music_paused_by_wake", False):
            self.was_music_paused_by_wake = False
        if self.voice_enabled:
            duck_active_mpv(True, 18)

    def enqueue_bridge_phrase(self, _alert_info=None):
        """Joue une alerte sonore moderne et discrète indiquant que la réponse est en cours de construction."""
        if not self.voice_enabled or getattr(self, "is_stream_finished", False):
            return
        # Ne pas jouer d'alerte si la vraie réponse a déjà commencé à parler ou est en file
        if self.speech_queue or self.is_speaking_sentence or self.speech_buffer.strip():
            return
        try:
            sound_path = getattr(self, "thinking_sound_path", None)
            if not sound_path or not os.path.exists(sound_path):
                sound_path = ensure_thinking_sound()
                self.thinking_sound_path = sound_path
            for player in ["pw-play", "paplay", "aplay"]:
                if shutil.which(player):
                    subprocess.Popen([player, sound_path], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                    return
            if hasattr(self, "thinking_sound"):
                self.thinking_sound.play()
        except Exception as e:
            print(f"[GUI] Erreur lecture alerte moderne : {e}")

    def handle_barge_in(self):
        self.stop_speaking()
        self._safe_stop_thread("chat_thread", 500)

    def feed_chunk(self, chunk):
        if not self.voice_enabled or getattr(self, "tts_thoughts_stopped", False):
            return
        self.speech_buffer += chunk

        # Si le buffer correspond à un message d'échec de tâche, le remplacer par un court résumé vocal et stopper le reste
        summary = self._summarize_task_failure_for_tts(self.speech_buffer)
        if summary is not None and self.speech_buffer.strip() != summary:
            self.speech_queue.clear()
            self.speech_buffer = summary
            self.tts_thoughts_stopped = True
        
        # Check if we hit the thought markers in the accumulated buffer
        thought_markers = [
            "**Pensée interne de Pixel :**",
            "**Pensée interne de Pixel:**",
            "Pensée interne de Pixel :",
            "Pensée interne de Pixel:",
            "**Pensée interne :**",
            "**Pensée interne:**",
            "Pensée interne :",
            "Pensée interne:"
        ]
        for marker in thought_markers:
            idx = self.speech_buffer.find(marker)
            if idx != -1:
                # Keep only text before the marker, and flag to stop further chunks
                self.speech_buffer = self.speech_buffer[:idx]
                self.tts_thoughts_stopped = True
                break
        
        while True:
            boundary = -1
            for i, c in enumerate(self.speech_buffer):
                if c in ['.', '?', '!', '\n']:
                    # Exclude floats (e.g. 1.0)
                    if c == '.' and i + 1 < len(self.speech_buffer) and self.speech_buffer[i+1].isdigit():
                        continue
                    # Exclude repeated punctuation (e.g. ..., !!!, ???) by waiting for the last one
                    if i + 1 < len(self.speech_buffer) and self.speech_buffer[i+1] == c:
                        continue
                    # Exclude mixed trailing punctuation (e.g. ?!, !?) by waiting for the last one
                    if i + 1 < len(self.speech_buffer) and self.speech_buffer[i+1] in ['.', '?', '!', '\n']:
                        continue
                    boundary = i
                    break
                    
            if boundary != -1:
                sentence = self.speech_buffer[:boundary + 1]
                self.speech_buffer = self.speech_buffer[boundary + 1:]
                
                # Check for incomplete <thought> blocks
                if "<thought>" in sentence and "</thought>" not in sentence:
                    # Put it back and wait
                    self.speech_buffer = sentence + self.speech_buffer
                    break
                    
                # Clean HTML/XML, markdown and human vocal tics ("Hm", "Hmm", "Hum", "Euh")
                sentence = self._clean_tts_sentence(sentence)
                
                # Verify that it has at least one alphanumeric character
                if len(sentence) > 1 and any(char.isalnum() for char in sentence):
                    self.speech_queue.append(sentence)
                    self._play_next_tts_sentence()
            else:
                break
                
        if getattr(self, "tts_thoughts_stopped", False):
            # Immediately process anything left in the buffer and stop
            self.finalize_speech()

    def finalize_speech(self):
        self.is_stream_finished = True
        if not self.voice_enabled:
            self.is_speaking_session = False
            duck_active_mpv(False)
            # Hands-free: start recording if continuous voice is enabled, mic not recording, and chat didn't fail
            if self.continuous_voice and not self.is_recording and not self.chat_failed:
                QTimer.singleShot(1200, self.start_microphone_recording)
            return
            
        remaining = self._clean_tts_sentence(self.speech_buffer)
        
        if len(remaining) > 1 and any(char.isalnum() for char in remaining):
            self.speech_queue.append(remaining)
        self.speech_buffer = ""
        self._play_next_tts_sentence()

    def _play_next_tts_sentence(self):
        if not self.voice_enabled or self.is_speaking_sentence:
            return
            
        if not self.speech_queue:
            if self.is_stream_finished and not self.is_speaking_sentence:
                self.is_speaking_session = False
                duck_active_mpv(False)
                if self.continuous_voice and not self.is_recording and not self.chat_failed:
                    QTimer.singleShot(1200, self.start_microphone_recording)
            return
            
        self.is_speaking_sentence = True
        duck_active_mpv(True, 18)
        sentence = self.speech_queue.pop(0)
        
        # Get speed and pitch settings from UI
        rate_val = self.sld_rate.value() / 100.0 if hasattr(self, 'sld_rate') else 1.0
        pitch_val = self.sld_pitch.value() / 100.0 if hasattr(self, 'sld_pitch') else 1.0
        
        # Download synthesis in background QThread to avoid player buffering glitched starts
        self._safe_stop_thread("tts_thread", 500)
        self.tts_thread = TTSDownloadThread(sentence, rate_val, pitch_val)
        self._track_thread(self.tts_thread)
        self.tts_thread.finished_signal.connect(self.handle_tts_download_finished, Qt.ConnectionType.QueuedConnection)
        self.tts_thread.start()

    def handle_tts_download_finished(self, local_path):
        if local_path and os.path.exists(local_path):
            self.current_tts_file = local_path
            self.media_player.setSource(QUrl.fromLocalFile(local_path))
            self.media_player.play()
        else:
            self.is_speaking_sentence = False
            QTimer.singleShot(80, self._play_next_tts_sentence)

    def _on_media_status_changed(self, status):
        # Detect end of audio file or invalid media
        if status in (QMediaPlayer.MediaStatus.EndOfMedia, QMediaPlayer.MediaStatus.InvalidMedia):
            self.is_speaking_sentence = False
            
            # Clean up the localized wav file
            if hasattr(self, "current_tts_file") and self.current_tts_file:
                try: os.unlink(self.current_tts_file)
                except Exception: pass
                self.current_tts_file = None
                
            QTimer.singleShot(80, self._play_next_tts_sentence)

    def stop_speaking(self):
        self.media_player.stop()
        self._safe_stop_thread("tts_thread", 500)
        if hasattr(self, "current_tts_file") and self.current_tts_file:
            try: os.unlink(self.current_tts_file)
            except Exception: pass
            self.current_tts_file = None
        self.speech_queue = []
        self.speech_buffer = ""
        self.is_speaking_sentence = False
        self.is_speaking_session = False
        duck_active_mpv(False)

    # ── CLEAN EXIT ──
    def closeEvent(self, event):
        # Terminate backend and worker threads on window close
        self.stop_speaking()
        self.stop_microphone_recording()
        
        self._safe_stop_thread("tts_thread", 500)
        self._safe_stop_thread("transcribe_thread", 500)
        self._safe_stop_thread("chat_thread", 500)
        self._safe_stop_thread("sleep_thread", 500)
        self._safe_stop_thread("sse_thread", 500)
        
        # Wait on any remaining active threads
        for t in list(self._active_threads):
            if t.isRunning():
                if hasattr(t, "stop"):
                    try: t.stop()
                    except Exception: pass
                t.wait(500)
            
        if hasattr(self, "tray_icon") and self.tray_icon:
            self.tray_icon.hide()

        if self.server_process:
            print("[GUI] Arrêt du serveur backend Pixel...")
            self.server_process.terminate()
            try:
                self.server_process.wait(timeout=2)
            except Exception:
                self.server_process.kill()
        event.accept()
        os._exit(0)

if __name__ == "__main__":
    _app_lock = ensure_single_instance()
    app = QApplication(sys.argv)
    window = MainWindow()
    window.show()
    sys.exit(app.exec())
