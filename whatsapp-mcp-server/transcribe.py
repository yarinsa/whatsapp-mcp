"""Hebrew speech to text for voice messages, on this machine's CPU.

Uses zipformer2-66m-streaming-he by Yakov Kolani, trained on ivrit.ai data
(CC-BY-4.0). The model (72 MB) is downloaded once; run this file to do that
ahead of time, as the Dockerfile does.
"""
import hashlib
import os
import subprocess
from typing import Callable, Optional

REVISION = "ee769a2a13b887f91572eec349458bfb0fe79e7a"
BASE_URL = f"https://huggingface.co/ivrit-ai/zipformer2-66m-streaming-he/resolve/{REVISION}/sherpa-onnx"
FILES = {  # sha256
    "encoder.int8.onnx": "6c6febcb74a09435315a1d872a6539f6e7fc2c333533f14c74edc0e85c49ffcd",
    "decoder.int8.onnx": "feb03e7c8aa761593a9284a6fa1e91259be3702de75f630062256c1a59c5a906",
    "joiner.int8.onnx": "1d2c6d8e6dabc5eb52de52e95718e9bdfbffbfe7ead3808fb5ffd74e83bd9cae",
    "tokens.txt": "e4ebb5e72a6aeef47437a55fa2308ebbedb7c51c557de7a89bf965c23ea9af4a",
}
MODEL_DIR = os.environ.get("WHATSAPP_ASR_DIR") or os.path.expanduser("~/.cache/whatsapp-mcp/zipformer2-66m-he")

RATE = 16000
MAX_SECONDS = 15 * 60


class CantTranscribe(Exception):
    """Says why, in words for the user."""


def fetch_model() -> str:
    """Download the model files that are missing, and return their folder."""
    import requests
    os.makedirs(MODEL_DIR, exist_ok=True)
    for name, digest in FILES.items():
        path = os.path.join(MODEL_DIR, name)
        if os.path.exists(path):
            continue
        response = requests.get(f"{BASE_URL}/{name}", timeout=120)
        response.raise_for_status()
        if hashlib.sha256(response.content).hexdigest() != digest:
            raise CantTranscribe(f"the speech model file {name} arrived damaged")
        part = f"{path}.{os.getpid()}.part"
        with open(part, "wb") as f:
            f.write(response.content)
        os.replace(part, path)
    return MODEL_DIR


def _samples(path: str):
    """The recording as 16 kHz mono floats, and whether it was cut at MAX_SECONDS."""
    import numpy as np
    try:
        raw = subprocess.run(
            ["ffmpeg", "-v", "error", "-i", path, "-t", str(MAX_SECONDS + 1), "-vn",
             "-ar", str(RATE), "-ac", "1", "-f", "f32le", "pipe:1"],
            capture_output=True, timeout=120).stdout
    except (OSError, subprocess.SubprocessError) as e:
        raise CantTranscribe(f"ffmpeg couldn't read the recording ({type(e).__name__})")
    if not raw:
        raise CantTranscribe("the recording is empty or damaged")
    audio = np.frombuffer(raw, np.float32)
    return audio[:MAX_SECONDS * RATE], len(audio) > MAX_SECONDS * RATE


def load_transcriber() -> Callable[[str], str]:
    """Load the model and return a function from audio path to text.

    The model takes about 350 MB of memory, so drop the function when done.
    """
    import numpy as np
    import requests
    import sherpa_onnx
    try:
        folder = fetch_model()
    except (requests.RequestException, OSError) as e:
        raise CantTranscribe(f"the speech model couldn't be downloaded ({type(e).__name__})")

    def file(name: str) -> str:
        return os.path.join(folder, name)

    recognizer = sherpa_onnx.OnlineRecognizer.from_transducer(
        tokens=file("tokens.txt"), encoder=file("encoder.int8.onnx"), decoder=file("decoder.int8.onnx"),
        joiner=file("joiner.int8.onnx"), model_type="zipformer2", num_threads=2)

    def transcribe(path: str) -> str:
        audio, cut = _samples(path)
        stream = recognizer.create_stream()
        stream.accept_waveform(RATE, audio)
        stream.accept_waveform(RATE, np.zeros(RATE * 3 // 2, np.float32))  # flushes the last words
        stream.input_finished()
        while recognizer.is_ready(stream):
            recognizer.decode_stream(stream)
        text = recognizer.get_result(stream).strip()
        if cut:
            text += f" [only the first {MAX_SECONDS // 60} minutes were transcribed]"
        return text

    return transcribe


if __name__ == "__main__":
    print("Speech model ready in", fetch_model())
