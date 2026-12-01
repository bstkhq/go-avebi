#!/usr/bin/env python3
"""Generate a reproducible 720p15 H.264/AAC/mov_text integration fixture."""

import argparse
from pathlib import Path
import subprocess
import tempfile


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path)
    output = parser.parse_args().output.resolve()
    output.parent.mkdir(parents=True, exist_ok=True)
    tracks = [
        ("spa", 440, 44100, "Hola, equipo!", "Segunda línea"),
        ("eng", 880, 48000, "Hello, team!", "Second line"),
        ("cat", 1320, 48000, "Bon dia, món!", "Segona línia"),
    ]
    with tempfile.TemporaryDirectory(prefix="avebi-multitrack-") as temporary:
        args = ["ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i",
                "color=c=blue:s=1280x720:r=15:d=3"]
        for _, tone, rate, _, _ in tracks:
            args += ["-f", "lavfi", "-i",
                     f"sine=frequency={tone}:sample_rate={rate}:duration=3"]
        for language, _, _, greeting, second_line in tracks:
            source = Path(temporary) / f"{language}.srt"
            source.write_text(
                "1\n00:00:00,250 --> 00:00:01,500\n"
                f"{greeting}\n{second_line}\n\n"
                "2\n00:00:02,000 --> 00:00:02,750\nFinal\n",
                encoding="utf-8",
            )
            args += ["-i", str(source)]
        for stream in range(7):
            args += ["-map", str(stream)]
        args += ["-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
                 "-g", "15", "-c:a", "aac", "-c:s", "mov_text"]
        for index, (language, *_) in enumerate(tracks):
            args += [f"-metadata:s:a:{index}", f"language={language}",
                     f"-metadata:s:s:{index}", f"language={language}"]
        subprocess.run(args + [str(output)], check=True)


if __name__ == "__main__":
    main()
