"""Local inference for Podsync advertisement removal.

Only model inference happens here, all removal decisions are made by Podsync.
"""
import argparse
import json
import os
import sys

SAMPLE_RATE = 16000
# Pauses at least this long separate chunks, so that each chunk gets its own language
CHUNK_PAUSE = 0.5
CHUNK_LIMIT = 24.0
# Speech rarely has fewer characters per second, less means the decoder lost track
MIN_TEXT_RATE = 5.0


def log(message):
    print(message, file=sys.stderr, flush=True)


def pick_device(requested):
    import ctranslate2

    if requested != "auto":
        return requested
    return "cuda" if ctranslate2.get_cuda_device_count() > 0 else "cpu"


def pick_compute_type(device, requested):
    import ctranslate2

    if requested != "auto":
        return requested
    supported = ctranslate2.get_supported_compute_types(device)
    # Older GPUs such as the GTX 10xx series have no efficient float16 support
    for candidate in ("int8_float16", "int8_float32", "int8", "float32"):
        if candidate in supported:
            return candidate
    return "default"


def with_fallback(args, run):
    """Runs inference, retrying on CPU if automatically selected GPU inference fails."""
    device = pick_device(args.device)
    try:
        return run(device, pick_compute_type(device, args.compute_type))
    except Exception as error:  # CUDA libraries, drivers and VRAM fail in various ways
        if args.device != "auto" or device == "cpu":
            raise
        log(f"GPU inference failed ({error}), falling back to CPU")
        return run("cpu", pick_compute_type("cpu", "auto"))


def group_speech(speech):
    """Groups voice activity regions (in samples) into chunks separated by pauses."""
    chunks = []
    for region in speech:
        if chunks:
            current = chunks[-1]
            pause = (region["start"] - current[1]) / SAMPLE_RATE
            length = (region["end"] - current[0]) / SAMPLE_RATE
            if pause < CHUNK_PAUSE and length <= CHUNK_LIMIT:
                current[1] = region["end"]
                current[2].append((region["start"], region["end"]))
                continue
        chunks.append([region["start"], region["end"], [(region["start"], region["end"])]])
    return chunks


def detect_languages(model, clips):
    if not model.model.is_multilingual:
        return [("en", 1.0)] * len(clips)

    result = []
    previous = None
    for clip in clips:
        language, probability, _ = model.detect_language(clip)
        # Very short clips are detected poorly, keep the language of the surrounding speech
        if previous and (probability < 0.5 or (len(clip) < SAMPLE_RATE * 2 and probability < 0.8)):
            language = previous
        previous = language
        result.append((language, probability))
    return result


def decode(model, clip, language):
    """Returns the segments of a clip and their duration weighted average log probability."""
    result, _ = model.transcribe(
        clip,
        language=language,
        beam_size=5,
        word_timestamps=True,
        condition_on_previous_text=False,
        vad_filter=False,
    )
    segments = list(result)
    duration = sum(s.end - s.start for s in segments)
    if duration <= 0:
        return segments, float("-inf")
    return segments, sum(s.avg_logprob * (s.end - s.start) for s in segments) / duration


def transcribe_clip(model, audio, start, end, detected, dominant):
    clip = audio[start:end]
    offset = start / SAMPLE_RATE
    language, probability = detected

    result, score = decode(model, clip, language)
    # Casual speech is often mistaken for a related language, which produces gibberish.
    # Let the transcription quality decide between the detected and the main language.
    if language != dominant:
        alternative, alternative_score = decode(model, clip, dominant)
        if alternative_score > score:
            language, result = dominant, alternative

    segments = []
    for segment in result:
        text = segment.text.strip()
        if not text:
            continue
        words = segment.words or []
        seg_start = words[0].start if words else segment.start
        seg_end = words[-1].end if words else segment.end
        seg_end = min(seg_end, len(clip) / SAMPLE_RATE)
        seg_start = min(seg_start, seg_end)
        segments.append(
            {
                "start": round(offset + seg_start, 3),
                "end": round(offset + seg_end, 3),
                "text": text,
                "language": language,
                "language_probability": round(float(probability), 3),
            }
        )
    return segments


def transcribe(args, payload):
    from faster_whisper import WhisperModel
    from faster_whisper.audio import decode_audio
    from faster_whisper.vad import VadOptions, get_speech_timestamps

    audio = decode_audio(payload["audio"], sampling_rate=SAMPLE_RATE)
    speech = get_speech_timestamps(
        audio,
        VadOptions(min_silence_duration_ms=250, max_speech_duration_s=CHUNK_LIMIT, speech_pad_ms=100),
    )
    chunks = group_speech(speech)

    def run(device, compute_type):
        log(f"loading whisper model {args.model} on {device} ({compute_type})")
        model = WhisperModel(
            args.model,
            device=device,
            compute_type=compute_type,
            cpu_threads=os.cpu_count() or 4,
            download_root=args.cache_dir,
        )

        languages = detect_languages(model, [audio[start:end] for start, end, _ in chunks])
        # Speech time per language decides what the episode is mainly spoken in
        totals = {}
        for (start, end, _), (language, _) in zip(chunks, languages):
            totals[language] = totals.get(language, 0) + end - start
        dominant = max(totals, key=totals.get) if totals else "en"

        segments = []
        for index, (start, end, regions) in enumerate(chunks):
            pieces = [transcribe_clip(model, audio, start, end, languages[index], dominant)]
            # A language change within a chunk can derail the decoder, retry at the pauses
            text = "".join(s["text"] for s in pieces[0])
            if len(regions) > 1 and len(text) < MIN_TEXT_RATE * (end - start) / SAMPLE_RATE:
                clips = [audio[a:b] for a, b in regions]
                pieces = [
                    transcribe_clip(model, audio, a, b, detected, dominant)
                    for (a, b), detected in zip(regions, detect_languages(model, clips))
                ]
            for piece in pieces:
                segments.extend(piece)
            if index % 25 == 0:
                log(f"transcribed chunk {index + 1}/{len(chunks)}")
        return {"duration": len(audio) / SAMPLE_RATE, "segments": segments}

    return with_fallback(args, run)


def resolve_model(model, cache_dir):
    if os.path.isdir(model):
        return model
    from huggingface_hub import snapshot_download

    repo, _, revision = model.partition("@")
    try:
        return snapshot_download(repo, revision=revision or None, cache_dir=cache_dir, local_files_only=True)
    except Exception:
        log(f"downloading classifier model {model}")
        return snapshot_download(repo, revision=revision or None, cache_dir=cache_dir)


def classify(args, payload):
    """Returns the probability of the answer YES for every prompt."""
    import ctranslate2
    import numpy as np
    from tokenizers import Tokenizer

    path = resolve_model(args.model, args.cache_dir)
    tokenizer = Tokenizer.from_file(os.path.join(path, "tokenizer.json"))
    yes = tokenizer.encode("YES", add_special_tokens=False).ids[0]
    no = tokenizer.encode("NO", add_special_tokens=False).ids[0]

    def tokens(prompt):
        text = (
            f"<|im_start|>system\n{payload['system']}<|im_end|>\n"
            f"<|im_start|>user\n{prompt}<|im_end|>\n"
            "<|im_start|>assistant\n"
        )
        return tokenizer.encode(text, add_special_tokens=False).tokens

    def run(device, compute_type):
        log(f"loading classifier {args.model} on {device} ({compute_type})")
        generator = ctranslate2.Generator(
            path, device=device, compute_type=compute_type, intra_threads=os.cpu_count() or 4
        )

        probabilities = []
        for index, prompt in enumerate(payload["prompts"]):
            result = generator.generate_batch(
                [tokens(prompt)],
                max_length=1,
                include_prompt_in_result=False,
                return_logits_vocab=True,
            )[0]
            logits = np.array(result.logits[0][0].to_device(ctranslate2.Device.cpu)
                              if hasattr(result.logits[0][0], "to_device") else result.logits[0][0])
            logits = logits.reshape(-1)
            pair = np.array([logits[yes], logits[no]], dtype=np.float64)
            pair = np.exp(pair - pair.max())
            probabilities.append(float(pair[0] / pair.sum()))
            if index % 25 == 0:
                log(f"classified block {index + 1}/{len(payload['prompts'])}")
        return {"probabilities": probabilities}

    return with_fallback(args, run)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("command", choices=["check", "transcribe", "classify"])
    parser.add_argument("--input")
    parser.add_argument("--output")
    parser.add_argument("--model")
    parser.add_argument("--device", default="auto")
    parser.add_argument("--compute-type", default="auto")
    parser.add_argument("--cache-dir")
    args = parser.parse_args()

    if args.command == "check":
        import ctranslate2  # noqa: F401
        import faster_whisper  # noqa: F401
        import tokenizers  # noqa: F401
        return

    with open(args.input, encoding="utf-8") as source:
        payload = json.load(source)

    command = transcribe if args.command == "transcribe" else classify
    result = command(args, payload)

    with open(args.output, "w", encoding="utf-8") as target:
        json.dump(result, target, ensure_ascii=False)


if __name__ == "__main__":
    main()
