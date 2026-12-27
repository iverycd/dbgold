#!/usr/bin/env python3
"""Render only the 150-second Mandarin voice stem from the local script.

Uses the supplied multi-lingual Kokoro v1.1 model with its off-the-shelf voice,
sherpa-onnx 2.0.4 and the local FFmpeg binary. No network access is needed.
Run from demo with the same Python environment as the project build.
"""
from pathlib import Path
import json
import os
import re
import shutil
import subprocess
import sys
import wave

import numpy as np

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / 'build/tts'))
WORK = ROOT / 'build/voice'
MODEL = ROOT / 'build/kokoro-multi-lang-v1_1'
SCRIPT = ROOT / 'src/script.json'
STEM = ROOT / 'assets/audio/Narration.wav'
FFMPEG = os.environ.get('FFMPEG') or next(
    (str(p) for p in (ROOT / 'node_modules/@ffmpeg-installer').glob('*/ffmpeg') if p.is_file()),
    shutil.which('ffmpeg'))
RATE = 48000
DURATION = 150.0
SPEAKER = 20
WORK.mkdir(parents=True, exist_ok=True)


def engine():
    import sherpa_onnx
    # Mandarin tone changes and polyphonic words in this script. Keep the
    # upstream model files intact by using a separate pronunciation dictionary.
    terms = {
        '一笔':'ㄧ 4 ㄅ ㄧ 3', '一次':'ㄧ 2 ㄘ ㄭ 4', '一处':'ㄧ 2 ㄔ ㄨ 4',
        '一组':'ㄧ 4 ㄗ ㄨ 3', '一样':'ㄧ 2 阳 4', '一下':'ㄧ 2 ㄒ 压 4',
        '一小时':'ㄧ 4 ㄒ 要 3 ㄕ 十 2', '选中':'ㄒ 元 3 ㄓ 中 4',
        '管理':'ㄍ 万 2 ㄌ ㄧ 3', '五组':'ㄨ 2 ㄗ ㄨ 3',
        '只选':'ㄓ 十 2 ㄒ 元 3', '三百五十':'ㄙ ㄢ 1 ㄅ ㄞ 2 ㄨ 3 ㄕ 十 2',
        '五百五十':'ㄨ 3 ㄅ ㄞ 2 ㄨ 3 ㄕ 十 2',
        '每行':'ㄇ ㄟ 3 ㄏ ㄤ 2', '十行':'ㄕ 十 2 ㄏ ㄤ 2',
        '哪些':'ㄋ ㄚ 3 ㄒ ㄝ 1', '角':'ㄐ 月 2', '角色':'ㄐ 月 2 ㄙ ㄜ 4',
    }
    chinese = WORK / 'terms-zh.txt'
    vocab = (MODEL / 'lexicon-zh.txt').read_text().splitlines()
    chinese.write_text('\n'.join(s for s in vocab if s.partition(' ')[0] not in terms) + '\n' +
                       ''.join(f'{k} {v}\n' for k,v in terms.items()), encoding='utf8')
    english = WORK / 'terms-en.txt'
    english.write_text((MODEL / 'lexicon-us-en.txt').read_text().rstrip() +
                       '\ndbgold d ˈ i b ˈ i ɡ ˈ O ʊ l d\n', encoding='utf8')
    kokoro = sherpa_onnx.OfflineTtsKokoroModelConfig(
        model=str(MODEL / 'model.onnx'), tokens=str(MODEL / 'tokens.txt'),
        voices=str(MODEL / 'voices.bin'), data_dir=str(MODEL / 'espeak-ng-data'),
        lexicon=str(chinese)+','+str(english))
    model = sherpa_onnx.OfflineTtsModelConfig(kokoro=kokoro, num_threads=5, provider='cpu')
    return sherpa_onnx.OfflineTts(sherpa_onnx.OfflineTtsConfig(model=model, max_num_sentences=1))


def voice(tts, text, speaker, speed):
    audio = tts.generate(text, sid=speaker, speed=float(speed))
    samples = np.asarray(audio.samples, dtype=np.float32)
    if not len(samples) or not np.isfinite(samples).all() or np.max(np.abs(samples)) < .01:
        raise RuntimeError('No audible samples generated for ' + text)
    return samples, audio.sample_rate


def trim(samples, sr):
    # Preserve plosives and breath noise, trim only leading/trailing quiet.
    width = sr // 100
    rms = np.sqrt(np.mean(np.square(samples[:len(samples)//width*width].reshape(-1,width)), axis=1))
    active = np.flatnonzero(rms > max(0.00012, rms.max()*.004))
    if not active.size:
        raise ValueError('No speech in generated cue.')
    left = max(0, (active[0]-5)*width)
    right = min(len(samples), (active[-1]+9)*width)
    clean = samples[left:right].copy()
    for i, side in [(int(sr*.009),clean),(int(sr*.026),clean[::-1])]:
        side[:i] *= np.sin(np.linspace(0, np.pi/2, i))**2
    return clean


def filter_pcm(samples, sr, filters, report=False):
    if not FFMPEG:
        raise FileNotFoundError('Set FFMPEG to the path of an FFmpeg executable')
    run = subprocess.run([FFMPEG, '-hide_banner', '-nostats', '-loglevel', 'info' if report else 'error',
                          '-f','f32le', '-ar', str(sr), '-ac','1','-i','pipe:0',
                          '-af',filters,'-f','f32le','-ar',str(RATE),'-ac','1','pipe:1'],
                         input=samples.astype('<f4').tobytes(),capture_output=True)
    if run.returncode:
        raise RuntimeError(run.stderr.decode())
    return np.frombuffer(run.stdout,dtype='<f4').copy(),run.stderr.decode()


def compress(clean, sr, available):
    # Model speed handles the pacing. A pitch-preserving stretch handles
    # small residual timing discrepancies without chopping any final syllable.
    tempo = max(1, len(clean)/sr/(available-.035)) if len(clean)/sr > available else 1
    pre = clean * (.77 / np.max(np.abs(clean)))
    audio, stats = filter_pcm(pre, sr,
        (f'atempo={tempo:.6f},' if tempo > 1 else '') +
        'highpass=f=72,equalizer=f=6900:t=q:w=1.25:g=-1.7,'
        'acompressor=threshold=0.15:ratio=2:attack=7:release=105:makeup=1,'
        'aresample=48000,ebur128=framelog=verbose', True)
    loudness = float(re.findall(r'\bI:\s*([-\d.]+) LUFS',stats)[-1])
    # Integrated loudness matched across lines, gentle saturating peak control.
    audio *= 10**((-18.5-loudness)/20)
    peak = np.abs(audio)
    high = peak > .68
    audio[high] = np.sign(audio[high]) * (.68 + .19 * np.tanh((peak[high]-.68)/.19))
    if len(audio) > available*RATE:
        raise RuntimeError(f'Voice exceeds slot by {len(audio)/RATE-available:.3f}s.')
    return audio,tempo


def cue(tts, text, seconds):
    # Mark the question for a clean, decisive ending in this voice.
    text = text.replace('怎么办？', '怎么办？！')
    speed = 1.
    raw,sr = voice(tts,text,SPEAKER,speed)
    clean = trim(raw,sr)
    natural = len(clean) / sr
    target = seconds - .095
    if natural > target or natural < target-.40:
        speed = round(max(.84,min(1.20, natural/(target-.065))),3)
        clean = trim(*voice(tts,text,SPEAKER,speed))
    audio,tempo = compress(clean,sr,seconds-.025)
    if text.endswith('怎么办？！'):
        # Suppress the trailing breath after 办, keeping the voiced vowel.
        last = np.flatnonzero(np.abs(audio) > .075)[-1]
        length = min(len(audio)-last, round(RATE*.062))
        audio[last:last+length] *= np.cos(np.linspace(0,np.pi/2,length))**2
        audio[last+length:] = 0
    return audio, dict(natural=round(natural,3), speed=speed, tempo=round(tempo,3))


def write_wav(path, samples, sr=RATE):
    path.parent.mkdir(parents=True,exist_ok=True)
    with wave.open(str(path),'wb') as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(sr)
        w.writeframes(np.rint(np.clip(samples,-1,1)*32767).astype('<i2').tobytes())


def main():
    lines = json.loads(SCRIPT.read_text(encoding='utf8'))
    track = np.zeros(round(DURATION*RATE), dtype=np.float32)
    last = 0
    tts = engine()
    measurements = []
    for no,line in enumerate(lines,1):
        start,end = line[:2]
        if not last <= start < end <= DURATION:
            raise ValueError('Unordered or overlapping cue '+str(no))
        oral = line[-1].replace('用 D B Gold','用 DBGold')
        audio, timing = cue(tts, oral, end-start)
        first = round(start*RATE)
        last = (first+len(audio))/RATE
        if last > end:
            raise ValueError('Overlong cue '+str(no))
        track[first:first+len(audio)] = audio
        measurement = dict(n=no, start=start, end=end, actual_end=round(last,3), **timing)
        measurements.append(measurement)
        print(measurement,line[2],flush=True)
        write_wav(WORK / f'line-{no:02d}.wav',audio)
    (WORK/'timings.json').write_text(json.dumps(measurements,indent=2))
    write_wav(WORK / 'Narration.wav',track)
    STEM.parent.mkdir(parents=True,exist_ok=True)
    os.replace(WORK / 'Narration.wav', STEM)
    print(f'Wrote {STEM.name}: {len(track)/RATE:.2f}s {RATE}Hz PCM16 mono')


if __name__ == '__main__':
    main()
