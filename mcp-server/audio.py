import asyncio
import json
import os
import subprocess
import sys
import tempfile
from contextlib import asynccontextmanager
from pathlib import Path


def outbox_file(outbox: Path, raw: str) -> Path:
    path = Path(raw)
    if not path.is_absolute() or not path.resolve().is_relative_to(outbox):
        raise ValueError(f"Place the file in {outbox} and provide its absolute path")
    if not path.is_file() or not 0 < path.stat().st_size <= 64 << 20:
        raise ValueError("Expected a nonempty regular file up to 64 MiB")
    return path.resolve()


async def run(*args: str, timeout: int = 90) -> bytes:
    try:
        result = await asyncio.to_thread(subprocess.run, args, stdin=subprocess.DEVNULL,
                                         capture_output=True, check=True, timeout=timeout)
    except FileNotFoundError as exc:
        raise RuntimeError(f"Install {args[0]} and add it to PATH") from exc
    except subprocess.TimeoutExpired as exc:
        raise RuntimeError(f"Media processing timed out after {timeout}s") from exc
    except subprocess.CalledProcessError as exc:
        detail = exc.stderr.decode(errors="replace").strip()[-500:]
        raise RuntimeError(f"Media processing failed: {detail}") from exc
    return result.stdout


def ffmpeg(path: Path) -> list[str]:
    return ["ffmpeg", "-nostdin", "-loglevel", "error", "-protocol_whitelist", "file,pipe",
            "-format_whitelist", "wav,ogg,mp3,mov,matroska,webm,flac,aac,avi,amr,aiff,image2,jpeg_pipe,png_pipe,webp_pipe,gif",
            "-i", str(path)]


@asynccontextmanager
async def voice_file(outbox: Path, raw: str):
    path = outbox_file(outbox, raw)
    with path.open("rb") as source:
        header = source.read(128)
    if header.startswith(b"OggS") and b"OpusHead" in header:
        yield path
        return
    with tempfile.TemporaryDirectory(dir=outbox) as folder:
        output = Path(folder) / "voice.ogg"
        await run(*ffmpeg(path), "-vn", "-map_metadata", "-1", "-c:a", "libopus", "-ac", "1",
                  "-b:a", "32k", "-ar", "48000", "-application", "voip", str(output))
        yield output


async def preview(path: Path) -> list[bytes]:
    with tempfile.TemporaryDirectory() as folder:
        await run(*ffmpeg(path), "-vf", r"select=not(mod(n\,60)),scale=min(1024\,iw):-2",
                  "-fps_mode", "vfr", "-frames:v", "6", str(Path(folder) / "%02d.jpg"))
        frames = [p.read_bytes() for p in sorted(Path(folder).glob("*.jpg"))]
        if not frames:
            raise ValueError("No viewable frames")
        return frames


async def transcribe(path: Path, language: str, translate: bool) -> dict:
    model = os.getenv("WHATSAPP_WHISPER_MODEL")
    if not model or not Path(model).is_dir():
        raise ValueError("Install the transcription extra and set WHATSAPP_WHISPER_MODEL to a local model directory")
    data = await run(sys.executable, __file__, model, str(path), language, "translate" if translate else "transcribe",
                     timeout=600)
    return json.loads(data)


if __name__ == "__main__":
    # Keep native model loading, CPU work and diagnostic output off the MCP process.
    from faster_whisper import WhisperModel

    _, model_dir, filename, lang, task = sys.argv
    model = WhisperModel(model_dir, device="cpu", compute_type="int8", local_files_only=True)
    segments, info = model.transcribe(filename, language=lang or None, task=task)
    print(json.dumps({"language": info.language, "text": "".join(s.text for s in segments).strip()}))
