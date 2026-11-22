"""Short-lived transcription process.

The MCP server starts one of these per transcription request and it exits as
soon as the work is done. That is the whole point: the Whisper model and the
working memory MLX keeps around it are several gigabytes, and a process that
exits gives all of it back to macOS. Loaded inside the server instead, it
stayed resident for as long as Claude was open — once per account.

Protocol: one JSON object on stdin, one JSON object on stdout.

  in:  {"model": "<hf repo>", "language": "pt" | null, "paths": ["..."]}
  out: {"results": [{"text", "language", "duration_seconds"} | {"error"}]}

Results are in the same order as the paths. A file that fails gets an
{"error": ...} entry rather than sinking the whole batch.
"""
import json
import os
import sys


def main() -> int:
    request = json.load(sys.stdin)

    # Keep the real stdout for the result only. mlx_whisper, huggingface_hub
    # and ffmpeg can all print, and a stray progress line would corrupt the
    # JSON the server is waiting to parse. Redirect at the file-descriptor
    # level so child processes are covered too.
    result_fd = os.dup(1)
    os.dup2(2, 1)

    import mlx_whisper

    results = []
    for path in request["paths"]:
        kwargs = {"path_or_hf_repo": request["model"], "verbose": False}
        if request.get("language"):
            kwargs["language"] = request["language"]
        try:
            out = mlx_whisper.transcribe(path, **kwargs)
            segments = out.get("segments") or []
            results.append({
                "text": out["text"].strip(),
                "language": out.get("language", "unknown"),
                "duration_seconds": segments[-1]["end"] if segments else 0.0,
            })
        except Exception as e:  # one bad file must not lose the others
            results.append({"error": f"{type(e).__name__}: {e}"})

    with os.fdopen(result_fd, "w") as fh:
        json.dump({"results": results}, fh)
    return 0


if __name__ == "__main__":
    sys.exit(main())
