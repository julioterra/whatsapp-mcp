"""Local speech-to-text for WhatsApp voice messages.

Transcription runs entirely on this machine. Voice notes are personal
messages, so sending them to a hosted API would contradict the rule the rest
of this install is built around; MLX also happens to be faster than the
CPU alternatives on Apple Silicon.

Results are cached in a database of their own rather than in messages.db,
because the message store is disposable — it gets deleted and re-synced when
a session breaks — and transcription is the expensive part to redo.

The model runs in a separate short-lived process (transcribe_worker.py), not
in this server. Loaded here it stayed in memory for as long as Claude was
open, several gigabytes per account; a process that exits gives it all back.
"""
import json
import os
import sqlite3
import subprocess
import sys
import time
from dataclasses import dataclass
from typing import List, Optional, Tuple, Union

import config

# Whisper large-v3-turbo: measured at ~24x realtime and 1.7GB peak RSS on
# Apple Silicon. The smaller models are quicker to load but mis-hear proper
# names badly enough to make messages misleading rather than merely rough.
MODEL_REPO = config.WHISPER_MODEL
TRANSCRIPTS_DB_PATH = config.TRANSCRIPTS_DB_PATH

_WORKER = os.path.join(os.path.dirname(os.path.abspath(__file__)),
                       "transcribe_worker.py")

# Generous because the very first run also downloads the model.
WORKER_TIMEOUT_SECONDS = 900


@dataclass
class Transcript:
    text: str
    language: str
    duration_seconds: float
    model: str
    cached: bool


def _connect() -> sqlite3.Connection:
    conn = sqlite3.connect(TRANSCRIPTS_DB_PATH)
    conn.execute("""
        CREATE TABLE IF NOT EXISTS transcriptions (
            message_id TEXT,
            chat_jid TEXT,
            text TEXT,
            language TEXT,
            duration_seconds REAL,
            model TEXT,
            transcribed_at TIMESTAMP,
            PRIMARY KEY (message_id, chat_jid)
        )
    """)
    return conn


def get_cached(message_id: str, chat_jid: str) -> Optional[Transcript]:
    """Return a previously stored transcript, or None.

    A transcript produced by a different model is treated as a miss, so
    changing WHATSAPP_WHISPER_MODEL re-transcribes rather than silently
    serving output from the old one.
    """
    conn = _connect()
    try:
        row = conn.execute(
            """SELECT text, language, duration_seconds, model
               FROM transcriptions
               WHERE message_id = ? AND chat_jid = ? AND model = ?""",
            (message_id, chat_jid, MODEL_REPO),
        ).fetchone()
    finally:
        conn.close()

    if row is None:
        return None
    return Transcript(text=row[0], language=row[1], duration_seconds=row[2],
                      model=row[3], cached=True)


def _store(message_id: str, chat_jid: str, transcript: Transcript) -> None:
    conn = _connect()
    try:
        conn.execute(
            """INSERT OR REPLACE INTO transcriptions
               (message_id, chat_jid, text, language, duration_seconds, model,
                transcribed_at)
               VALUES (?, ?, ?, ?, ?, ?, ?)""",
            (message_id, chat_jid, transcript.text, transcript.language,
             transcript.duration_seconds, transcript.model,
             time.strftime("%Y-%m-%d %H:%M:%S")),
        )
        conn.commit()
    finally:
        conn.close()


def _run_worker(paths: List[str], language: Optional[str] = None) -> List[dict]:
    """Run the worker over `paths` and return its raw per-file results.

    Each entry is either {"text", "language", "duration_seconds"} or
    {"error"}, in the same order as the paths. Raises RuntimeError only when
    the worker as a whole failed.
    """
    request = json.dumps({"model": MODEL_REPO, "language": language,
                          "paths": list(paths)})
    try:
        proc = subprocess.run(
            [sys.executable, _WORKER],
            input=request, capture_output=True, text=True,
            timeout=WORKER_TIMEOUT_SECONDS,
        )
    except subprocess.TimeoutExpired:
        raise RuntimeError(
            f"transcription worker gave up after {WORKER_TIMEOUT_SECONDS}s")

    if proc.returncode != 0:
        tail = (proc.stderr or "").strip().splitlines()[-5:]
        raise RuntimeError(
            f"transcription worker exited with {proc.returncode}: "
            + " | ".join(tail))

    return json.loads(proc.stdout)["results"]


def _to_transcript(result: dict) -> Transcript:
    return Transcript(
        text=result["text"],
        language=result["language"],
        duration_seconds=result["duration_seconds"],
        model=MODEL_REPO,
        cached=False,
    )


def transcribe_files(paths: List[str],
                     language: Optional[str] = None) -> List[Transcript]:
    """Transcribe audio files in a separate process that exits afterwards.

    The model is never loaded into this server. A worker process loads it,
    transcribes every path, hands back the text and exits, which returns all
    of its memory to the system. The price is loading the model again on each
    call — a few seconds — so pass several paths at once when you have them.

    Raises RuntimeError if the worker fails or any file could not be
    transcribed.
    """
    transcripts = []
    for path, result in zip(paths, _run_worker(paths, language)):
        if "error" in result:
            raise RuntimeError(f"{os.path.basename(path)}: {result['error']}")
        transcripts.append(_to_transcript(result))
    return transcripts


def transcribe_file(path: str, language: Optional[str] = None) -> Transcript:
    """Transcribe one audio file. See transcribe_files."""
    return transcribe_files([path], language=language)[0]


def transcribe_message(message_id: str, chat_jid: str, media_path: str,
                       language: Optional[str] = None) -> Transcript:
    """Transcribe a voice message, reusing a cached result when there is one."""
    cached = get_cached(message_id, chat_jid)
    if cached is not None:
        return cached

    transcript = transcribe_file(media_path, language=language)
    _store(message_id, chat_jid, transcript)
    return transcript


def transcribe_messages(items: List[Tuple[str, str, str]],
                        language: Optional[str] = None
                        ) -> List[Union[Transcript, str]]:
    """Transcribe several voice messages with one model load.

    `items` is a list of (message_id, chat_jid, media_path). Returns one entry
    per item, in order: a Transcript, or an error string for a file that could
    not be transcribed. Successful results are cached as they would be by
    transcribe_message; one bad file does not lose the others.
    """
    if not items:
        return []
    results = _run_worker([path for _, _, path in items], language)
    out: List[Union[Transcript, str]] = []
    for (message_id, chat_jid, _), result in zip(items, results):
        if "error" in result:
            out.append(result["error"])
            continue
        transcript = _to_transcript(result)
        _store(message_id, chat_jid, transcript)
        out.append(transcript)
    return out
