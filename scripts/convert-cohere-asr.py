"""Cohere Transcribe (cohere_asr) safetensors -> GGUF for CrispASR.

Runs CrispASR's own converter (convert-cohere-asr-to-gguf.py, next to this
file or given with --crispasr-converter) and fills in what checkpoints saved
by transformers 5 lack, so fine-tunes such as
Flurin17/cohere-transcribe-swiss-german convert like the original:

- tensor names carry a "model." prefix: it is taken off;
- the mel filterbank and the window of the feature extractor are not saved
  (they are constants, not weights): they are computed as NeMo computes them
  (librosa's Slaney mel filters, a symmetric Hann window);
- there is no tokenizer.model: the vocabulary is read from tokenizer.json.

Usage: python convert-cohere-asr.py --model-dir DIR --output OUT.gguf
"""

import importlib.util
import json
import os
import sys

import numpy as np


def load_converter(path):
    spec = importlib.util.spec_from_file_location("crispasr_cohere_convert", path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def slaney_mel_filters(sr, n_fft, n_mels, fmin=0.0, fmax=None):
    """librosa.filters.mel(sr, n_fft, n_mels, fmin, fmax, htk=False, norm="slaney")."""
    fmax = sr / 2.0 if fmax is None else fmax
    f_sp = 200.0 / 3
    min_log_hz = 1000.0
    min_log_mel = min_log_hz / f_sp
    logstep = np.log(6.4) / 27.0

    def hz_to_mel(f):
        f = np.asanyarray(f, dtype=np.float64)
        m = f / f_sp
        return np.where(f >= min_log_hz, min_log_mel + np.log(np.maximum(f, 1e-10) / min_log_hz) / logstep, m)

    def mel_to_hz(m):
        m = np.asanyarray(m, dtype=np.float64)
        f = f_sp * m
        return np.where(m >= min_log_mel, min_log_hz * np.exp(logstep * (m - min_log_mel)), f)

    fftfreqs = np.fft.rfftfreq(n=n_fft, d=1.0 / sr)
    mel_f = mel_to_hz(np.linspace(hz_to_mel(fmin), hz_to_mel(fmax), n_mels + 2))
    fdiff = np.diff(mel_f)
    ramps = np.subtract.outer(mel_f, fftfreqs)
    weights = np.zeros((n_mels, len(fftfreqs)), dtype=np.float64)
    for i in range(n_mels):
        lower = -ramps[i] / fdiff[i]
        upper = ramps[i + 2] / fdiff[i + 1]
        weights[i] = np.maximum(0, np.minimum(lower, upper))
    enorm = 2.0 / (mel_f[2:n_mels + 2] - mel_f[:n_mels])
    weights *= enorm[:, np.newaxis]
    return weights.astype(np.float32)


def symmetric_hann(n):
    """torch.hann_window(n, periodic=False)."""
    return (0.5 - 0.5 * np.cos(2.0 * np.pi * np.arange(n) / (n - 1))).astype(np.float32)


def featurizer_constants(model_dir):
    pre = {}
    for name in ("preprocessor_config.json", "processor_config.json", "config.json"):
        p = os.path.join(model_dir, name)
        if os.path.exists(p):
            with open(p, encoding="utf-8") as f:
                c = json.load(f)
            c = c.get("feature_extractor", c.get("preprocessor", c))
            for k, v in c.items():
                pre.setdefault(k, v)
    sr = int(pre.get("sampling_rate", pre.get("sample_rate", 16000)))
    n_fft = int(pre.get("n_fft", 512))
    n_mels = int(pre.get("feature_size", pre.get("features", 128)))
    win = int(pre.get("win_length", pre.get("n_window_size", round(float(pre.get("window_size", 0.025)) * sr))))
    fb = slaney_mel_filters(sr, n_fft, n_mels)[np.newaxis, :, :]  # [1, n_mels, n_fft/2+1]
    return {"preprocessor.featurizer.fb": fb, "preprocessor.featurizer.window": symmetric_hann(win)}


def vocab_from_tokenizer_json(model_dir):
    with open(os.path.join(model_dir, "tokenizer.json"), encoding="utf-8") as f:
        tok = json.load(f)
    vocab = {}
    model = tok.get("model", {})
    v = model.get("vocab")
    if isinstance(v, list):  # Unigram: [[piece, score], ...]
        for i, item in enumerate(v):
            vocab[i] = item[0] if isinstance(item, list) else item
    elif isinstance(v, dict):  # BPE / WordPiece: {piece: id}
        for piece, i in v.items():
            vocab[int(i)] = piece
    for t in tok.get("added_tokens", []):
        vocab[int(t["id"])] = t["content"]
    if not vocab:
        raise SystemExit("tokenizer.json has no vocabulary")
    return [vocab.get(i, f"<unused_{i}>") for i in range(max(vocab) + 1)]


def main():
    args = sys.argv[1:]
    here = os.path.dirname(os.path.abspath(__file__))
    conv_path = os.path.join(here, "convert-cohere-asr-to-gguf.py")
    if "--crispasr-converter" in args:
        i = args.index("--crispasr-converter")
        conv_path = args[i + 1]
        del args[i:i + 2]
    model_dir = "."
    if "--model-dir" in args:
        model_dir = args[args.index("--model-dir") + 1]

    conv = load_converter(conv_path)
    constants = featurizer_constants(model_dir)
    orig_open, orig_load, orig_vocab = conv.open_safetensors, conv.load_tensor, conv.load_vocab

    def open_safetensors(path):
        header, mm, off, f = orig_open(path)
        renamed = {}
        for k, info in header.items():
            renamed[k[len("model."):] if k.startswith("model.") else k] = info
        for k in constants:
            if k not in renamed:
                renamed[k] = {"socrates_constant": k}
                print(f"  {k}: not in the checkpoint, computed")
        return renamed, mm, off, f

    def load_tensor(header, mm, off, key):
        info = header[key]
        if "socrates_constant" in info:
            return constants[info["socrates_constant"]]
        return orig_load(header, mm, off, key)

    def load_vocab(md):
        if os.path.exists(os.path.join(md, "tokenizer.model")):
            return orig_vocab(md)
        print("  no tokenizer.model: the vocabulary comes from tokenizer.json")
        return vocab_from_tokenizer_json(md)

    conv.open_safetensors, conv.load_tensor, conv.load_vocab = open_safetensors, load_tensor, load_vocab
    sys.argv = [conv_path] + args
    conv.main()


if __name__ == "__main__":
    main()
