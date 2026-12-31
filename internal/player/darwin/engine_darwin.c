#include "engine_darwin.h"
#include "ringbuf.h"

#include <AudioToolbox/AudioToolbox.h>
#include <CoreAudio/CoreAudio.h>
#include <CoreFoundation/CoreFoundation.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#define GA_OUTPUT_RATE 48000.0
#define GA_OUTPUT_CHANNELS 2
#define GA_RINGBUF_SAMPLES (1 << 20) // ~10.9 seconds of stereo float32 PCM

enum {
    GA_STATE_STOPPED = 0,
    GA_STATE_PLAYING = 1,
    GA_STATE_PAUSED  = 2,
};

struct ga_engine {
    AudioUnit pitch_unit;
    AudioUnit output_unit;
    int au_initialized;

    ga_ringbuf rb;
    pthread_t decoder_thread;
    int decoder_running;

    pthread_mutex_t mu;
    ExtAudioFileRef ext_file;
    double file_sample_rate;
    int64_t file_total_frames;
    double duration_sec;

    _Atomic int state;
    _Atomic int stop_requested;
    _Atomic int eof_reached;
    _Atomic int seek_requested;
    _Atomic int flush_pending;
    _Atomic int64_t seek_target_frame;
    _Atomic int64_t played_frames;
    _Atomic float volume;
    _Atomic float rate;
};

static void format_id_to_string(UInt32 fmt, char out[16]) {
    switch (fmt) {
        case kAudioFormatFLAC:
            strncpy(out, "flac", 15);
            break;
        case kAudioFormatMPEG4AAC:
        case kAudioFormatMPEG4AAC_HE:
        case kAudioFormatMPEG4AAC_HE_V2:
            strncpy(out, "aac", 15);
            break;
        case kAudioFormatAppleLossless:
            strncpy(out, "alac", 15);
            break;
        case kAudioFormatMPEGLayer3:
            strncpy(out, "mp3", 15);
            break;
        case kAudioFormatLinearPCM:
            strncpy(out, "pcm", 15);
            break;
        default: {
            out[0] = (char)((fmt >> 24) & 0xFF);
            out[1] = (char)((fmt >> 16) & 0xFF);
            out[2] = (char)((fmt >> 8) & 0xFF);
            out[3] = (char)(fmt & 0xFF);
            out[4] = '\0';
            break;
        }
    }
    out[15] = '\0';
}

static CFURLRef create_file_url(const char *path) {
    if (!path) return NULL;
    return CFURLCreateFromFileSystemRepresentation(
        kCFAllocatorDefault, (const UInt8 *)path, (CFIndex)strlen(path), false);
}

int ga_probe_file(const char *path, ga_audio_info *out_info) {
    if (!path || !out_info) return -1;
    memset(out_info, 0, sizeof(*out_info));

    CFURLRef url = create_file_url(path);
    if (!url) return -1;

    ExtAudioFileRef file = NULL;
    OSStatus err = ExtAudioFileOpenURL(url, &file);
    CFRelease(url);
    if (err != noErr || !file) {
        return (int)err;
    }

    AudioStreamBasicDescription fileFmt;
    UInt32 propSize = sizeof(fileFmt);
    err = ExtAudioFileGetProperty(file, kExtAudioFileProperty_FileDataFormat, &propSize, &fileFmt);
    if (err != noErr) {
        ExtAudioFileDispose(file);
        return (int)err;
    }

    SInt64 totalFrames = 0;
    propSize = sizeof(totalFrames);
    ExtAudioFileGetProperty(file, kExtAudioFileProperty_FileLengthFrames, &propSize, &totalFrames);

    format_id_to_string(fileFmt.mFormatID, out_info->codec);
    out_info->sample_rate_hz = (int)fileFmt.mSampleRate;
    out_info->channels = (int)fileFmt.mChannelsPerFrame;
    out_info->bit_depth = (int)fileFmt.mBitsPerChannel;
    if (fileFmt.mSampleRate > 0 && totalFrames > 0) {
        out_info->duration_sec = (double)totalFrames / fileFmt.mSampleRate;
    }

    ExtAudioFileDispose(file);
    return 0;
}

int ga_list_output_devices(ga_output_device *out_devices, int max_devices) {
    if (!out_devices || max_devices <= 0) return 0;

    AudioObjectPropertyAddress defaultAddr = {
        kAudioHardwarePropertyDefaultOutputDevice,
        kAudioObjectPropertyScopeGlobal,
        kAudioObjectPropertyElementMain
    };
    AudioDeviceID defaultID = kAudioObjectUnknown;
    UInt32 sz = sizeof(defaultID);
    AudioObjectGetPropertyData(kAudioObjectSystemObject, &defaultAddr, 0, NULL, &sz, &defaultID);

    AudioObjectPropertyAddress devicesAddr = {
        kAudioHardwarePropertyDevices,
        kAudioObjectPropertyScopeGlobal,
        kAudioObjectPropertyElementMain
    };
    UInt32 dataSize = 0;
    if (AudioObjectGetPropertyDataSize(kAudioObjectSystemObject, &devicesAddr, 0, NULL, &dataSize) != noErr) {
        return 0;
    }
    int total = (int)(dataSize / sizeof(AudioDeviceID));
    if (total <= 0) return 0;

    AudioDeviceID *ids = (AudioDeviceID *)malloc(dataSize);
    if (!ids) return 0;
    if (AudioObjectGetPropertyData(kAudioObjectSystemObject, &devicesAddr, 0, NULL, &dataSize, ids) != noErr) {
        free(ids);
        return 0;
    }

    int count = 0;
    for (int i = 0; i < total && count < max_devices; i++) {
        AudioObjectPropertyAddress streamCfgAddr = {
            kAudioDevicePropertyStreamConfiguration,
            kAudioDevicePropertyScopeOutput,
            kAudioObjectPropertyElementMain
        };
        UInt32 cfgSize = 0;
        if (AudioObjectGetPropertyDataSize(ids[i], &streamCfgAddr, 0, NULL, &cfgSize) != noErr || cfgSize == 0) {
            continue;
        }
        AudioBufferList *bufList = (AudioBufferList *)malloc(cfgSize);
        if (!bufList) continue;
        int outCh = 0;
        if (AudioObjectGetPropertyData(ids[i], &streamCfgAddr, 0, NULL, &cfgSize, bufList) == noErr) {
            for (UInt32 b = 0; b < bufList->mNumberBuffers; b++) {
                outCh += (int)bufList->mBuffers[b].mNumberChannels;
            }
        }
        free(bufList);
        if (outCh <= 0) continue;

        ga_output_device *dev = &out_devices[count];
        memset(dev, 0, sizeof(*dev));
        dev->device_id = ids[i];
        dev->is_default = (ids[i] == defaultID) ? 1 : 0;

        CFStringRef cfName = NULL;
        UInt32 strSize = sizeof(cfName);
        AudioObjectPropertyAddress nameAddr = {
            kAudioObjectPropertyName,
            kAudioObjectPropertyScopeGlobal,
            kAudioObjectPropertyElementMain
        };
        if (AudioObjectGetPropertyData(ids[i], &nameAddr, 0, NULL, &strSize, &cfName) == noErr && cfName) {
            CFStringGetCString(cfName, dev->name, sizeof(dev->name), kCFStringEncodingUTF8);
            CFRelease(cfName);
        }

        CFStringRef cfUID = NULL;
        strSize = sizeof(cfUID);
        AudioObjectPropertyAddress uidAddr = {
            kAudioDevicePropertyDeviceUID,
            kAudioObjectPropertyScopeGlobal,
            kAudioObjectPropertyElementMain
        };
        if (AudioObjectGetPropertyData(ids[i], &uidAddr, 0, NULL, &strSize, &cfUID) == noErr && cfUID) {
            CFStringGetCString(cfUID, dev->uid, sizeof(dev->uid), kCFStringEncodingUTF8);
            CFRelease(cfUID);
        }
        count++;
    }

    free(ids);
    return count;
}

static int slice_clip_impl(
    const char *in_path,
    const char *out_path,
    double start_sec,
    double end_sec,
    AudioFileTypeID out_file_type,
    AudioStreamBasicDescription out_file_fmt,
    AudioStreamBasicDescription pcm_fmt
) {
    if (!in_path || !out_path || end_sec <= start_sec) return -1;
    if (start_sec < 0) start_sec = 0;

    CFURLRef inURL = create_file_url(in_path);
    CFURLRef outURL = create_file_url(out_path);
    if (!inURL || !outURL) {
        if (inURL) CFRelease(inURL);
        if (outURL) CFRelease(outURL);
        return -1;
    }

    ExtAudioFileRef inFile = NULL;
    OSStatus err = ExtAudioFileOpenURL(inURL, &inFile);
    CFRelease(inURL);
    if (err != noErr || !inFile) {
        CFRelease(outURL);
        return (int)err;
    }

    AudioStreamBasicDescription srcFmt;
    UInt32 propSize = sizeof(srcFmt);
    err = ExtAudioFileGetProperty(inFile, kExtAudioFileProperty_FileDataFormat, &propSize, &srcFmt);
    if (err != noErr) {
        ExtAudioFileDispose(inFile);
        CFRelease(outURL);
        return (int)err;
    }

    err = ExtAudioFileSetProperty(inFile, kExtAudioFileProperty_ClientDataFormat, sizeof(pcm_fmt), &pcm_fmt);
    if (err != noErr) {
        ExtAudioFileDispose(inFile);
        CFRelease(outURL);
        return (int)err;
    }

    SInt64 startFrameInSrc = (SInt64)(start_sec * srcFmt.mSampleRate);
    if (startFrameInSrc > 0) {
        err = ExtAudioFileSeek(inFile, startFrameInSrc);
        if (err != noErr) {
            ExtAudioFileDispose(inFile);
            CFRelease(outURL);
            return (int)err;
        }
    }

    ExtAudioFileRef outFile = NULL;
    err = ExtAudioFileCreateWithURL(outURL, out_file_type, &out_file_fmt, NULL, kAudioFileFlags_EraseFile, &outFile);
    CFRelease(outURL);
    if (err != noErr || !outFile) {
        ExtAudioFileDispose(inFile);
        return (int)err;
    }

    err = ExtAudioFileSetProperty(outFile, kExtAudioFileProperty_ClientDataFormat, sizeof(pcm_fmt), &pcm_fmt);
    if (err != noErr) {
        ExtAudioFileDispose(outFile);
        ExtAudioFileDispose(inFile);
        return (int)err;
    }

    SInt64 framesRemaining = (SInt64)((end_sec - start_sec) * pcm_fmt.mSampleRate);
    const UInt32 chunkFrames = 4096;
    UInt32 bufBytes = chunkFrames * pcm_fmt.mBytesPerFrame;
    void *buf = malloc(bufBytes);
    if (!buf) {
        ExtAudioFileDispose(outFile);
        ExtAudioFileDispose(inFile);
        return -1;
    }

    int status = 0;
    while (framesRemaining > 0) {
        UInt32 toRead = (framesRemaining < (SInt64)chunkFrames) ? (UInt32)framesRemaining : chunkFrames;
        AudioBufferList abl;
        abl.mNumberBuffers = 1;
        abl.mBuffers[0].mNumberChannels = pcm_fmt.mChannelsPerFrame;
        abl.mBuffers[0].mDataByteSize = toRead * pcm_fmt.mBytesPerFrame;
        abl.mBuffers[0].mData = buf;

        err = ExtAudioFileRead(inFile, &toRead, &abl);
        if (err != noErr) {
            status = (int)err;
            break;
        }
        if (toRead == 0) {
            break;
        }
        err = ExtAudioFileWrite(outFile, toRead, &abl);
        if (err != noErr) {
            status = (int)err;
            break;
        }
        framesRemaining -= (SInt64)toRead;
    }

    free(buf);
    ExtAudioFileDispose(outFile);
    ExtAudioFileDispose(inFile);
    return status;
}

int ga_slice_clip_wav(const char *in_path, const char *out_path, double start_sec, double end_sec) {
    ga_audio_info info;
    if (ga_probe_file(in_path, &info) != 0) return -1;
    double sr = info.sample_rate_hz > 0 ? (double)info.sample_rate_hz : 48000.0;
    UInt32 ch = info.channels > 0 ? (UInt32)info.channels : 2;

    AudioStreamBasicDescription pcm;
    memset(&pcm, 0, sizeof(pcm));
    pcm.mSampleRate = sr;
    pcm.mFormatID = kAudioFormatLinearPCM;
    pcm.mFormatFlags = kAudioFormatFlagIsSignedInteger | kAudioFormatFlagIsPacked;
    pcm.mBitsPerChannel = 16;
    pcm.mChannelsPerFrame = ch;
    pcm.mFramesPerPacket = 1;
    pcm.mBytesPerFrame = ch * 2;
    pcm.mBytesPerPacket = pcm.mBytesPerFrame;

    return slice_clip_impl(in_path, out_path, start_sec, end_sec, kAudioFileWAVEType, pcm, pcm);
}

int ga_slice_clip_aac(const char *in_path, const char *out_path, double start_sec, double end_sec, int target_rate_hz, int target_channels) {
    double sr = target_rate_hz > 0 ? (double)target_rate_hz : 44100.0;
    UInt32 ch = target_channels > 0 ? (UInt32)target_channels : 2;

    AudioStreamBasicDescription aac;
    memset(&aac, 0, sizeof(aac));
    aac.mSampleRate = sr;
    aac.mFormatID = kAudioFormatMPEG4AAC;
    aac.mChannelsPerFrame = ch;

    AudioStreamBasicDescription pcm;
    memset(&pcm, 0, sizeof(pcm));
    pcm.mSampleRate = sr;
    pcm.mFormatID = kAudioFormatLinearPCM;
    pcm.mFormatFlags = kAudioFormatFlagIsSignedInteger | kAudioFormatFlagIsPacked;
    pcm.mBitsPerChannel = 16;
    pcm.mChannelsPerFrame = ch;
    pcm.mFramesPerPacket = 1;
    pcm.mBytesPerFrame = ch * 2;
    pcm.mBytesPerPacket = pcm.mBytesPerFrame;

    return slice_clip_impl(in_path, out_path, start_sec, end_sec, kAudioFileM4AType, aac, pcm);
}

// Real-time CoreAudio render callback: strictly lock-free C ring buffer read,
// zero heap allocations, zero mutexes, zero Go runtime calls.
static OSStatus render_callback(
    void *inRefCon,
    AudioUnitRenderActionFlags *ioActionFlags,
    const AudioTimeStamp *inTimeStamp,
    UInt32 inBusNumber,
    UInt32 inNumberFrames,
    AudioBufferList *ioData
) {
    (void)ioActionFlags;
    (void)inTimeStamp;
    (void)inBusNumber;

    ga_engine *eng = (ga_engine *)inRefCon;
    int st = atomic_load_explicit(&eng->state, memory_order_acquire);
    float vol = atomic_load_explicit(&eng->volume, memory_order_relaxed);

    float *left = (float *)ioData->mBuffers[0].mData;
    float *right = (ioData->mNumberBuffers > 1) ? (float *)ioData->mBuffers[1].mData : NULL;

    // Consumer-owned ring buffer flush on seek (strict lock-free SPSC ownership).
    if (atomic_load_explicit(&eng->flush_pending, memory_order_acquire)) {
        ga_rb_clear(&eng->rb);
        atomic_store_explicit(&eng->flush_pending, 0, memory_order_release);
        memset(left, 0, inNumberFrames * sizeof(float));
        if (right) memset(right, 0, inNumberFrames * sizeof(float));
        return noErr;
    }

    if (st != GA_STATE_PLAYING) {
        memset(left, 0, inNumberFrames * sizeof(float));
        if (right) memset(right, 0, inNumberFrames * sizeof(float));
        return noErr;
    }

    float interleaved[4096 * GA_OUTPUT_CHANNELS];
    UInt32 offset = 0;
    while (offset < inNumberFrames) {
        UInt32 chunk = inNumberFrames - offset;
        if (chunk > 4096) chunk = 4096;
        size_t needSamples = (size_t)chunk * GA_OUTPUT_CHANNELS;
        size_t got = ga_rb_read(&eng->rb, interleaved, needSamples);
        size_t gotFrames = got / GA_OUTPUT_CHANNELS;
        for (size_t i = 0; i < gotFrames; i++) {
            left[offset + i] = interleaved[i * 2] * vol;
            if (right) right[offset + i] = interleaved[i * 2 + 1] * vol;
        }
        for (size_t i = gotFrames; i < chunk; i++) {
            left[offset + i] = 0.0f;
            if (right) right[offset + i] = 0.0f;
        }
        atomic_fetch_add_explicit(&eng->played_frames, (int64_t)gotFrames, memory_order_relaxed);
        offset += chunk;
    }

    if (atomic_load_explicit(&eng->eof_reached, memory_order_acquire) && ga_rb_available_read(&eng->rb) == 0) {
        atomic_store_explicit(&eng->state, GA_STATE_STOPPED, memory_order_release);
    }
    return noErr;
}

static void *decoder_loop(void *arg) {
    ga_engine *eng = (ga_engine *)arg;
    const UInt32 chunkFrames = 2048;
    float buf[2048 * GA_OUTPUT_CHANNELS];

    while (!atomic_load_explicit(&eng->stop_requested, memory_order_acquire)) {
        if (atomic_exchange_explicit(&eng->seek_requested, 0, memory_order_acq_rel)) {
            int64_t targetSrcFrame = atomic_load_explicit(&eng->seek_target_frame, memory_order_acquire);
            // Hand ring-buffer flush to the consumer thread to preserve strict SPSC invariants.
            atomic_store_explicit(&eng->flush_pending, 1, memory_order_release);
            for (int wait = 0; wait < 25 && atomic_load_explicit(&eng->flush_pending, memory_order_acquire); wait++) {
                if (atomic_load_explicit(&eng->stop_requested, memory_order_acquire)) {
                    break;
                }
                usleep(2000);
            }
            pthread_mutex_lock(&eng->mu);
            if (eng->ext_file) {
                ExtAudioFileSeek(eng->ext_file, (SInt64)targetSrcFrame);
            }
            double sr = eng->file_sample_rate;
            pthread_mutex_unlock(&eng->mu);
            atomic_store_explicit(&eng->eof_reached, 0, memory_order_release);
            if (sr > 0) {
                int64_t outFrame = (int64_t)(((double)targetSrcFrame / sr) * GA_OUTPUT_RATE);
                atomic_store_explicit(&eng->played_frames, outFrame, memory_order_release);
            }
        }

        if (atomic_load_explicit(&eng->eof_reached, memory_order_acquire)) {
            usleep(10000);
            continue;
        }

        if (ga_rb_available_write(&eng->rb) < (size_t)(chunkFrames * GA_OUTPUT_CHANNELS)) {
            usleep(5000);
            continue;
        }

        UInt32 numFrames = chunkFrames;
        AudioBufferList abl;
        abl.mNumberBuffers = 1;
        abl.mBuffers[0].mNumberChannels = GA_OUTPUT_CHANNELS;
        abl.mBuffers[0].mDataByteSize = chunkFrames * GA_OUTPUT_CHANNELS * sizeof(float);
        abl.mBuffers[0].mData = buf;

        pthread_mutex_lock(&eng->mu);
        OSStatus err = eng->ext_file ? ExtAudioFileRead(eng->ext_file, &numFrames, &abl) : -1;
        pthread_mutex_unlock(&eng->mu);

        if (err != noErr || numFrames == 0) {
            atomic_store_explicit(&eng->eof_reached, 1, memory_order_release);
            continue;
        }

        size_t samples = (size_t)numFrames * GA_OUTPUT_CHANNELS;
        size_t written = 0;
        while (written < samples && !atomic_load_explicit(&eng->stop_requested, memory_order_acquire)) {
            if (atomic_load_explicit(&eng->seek_requested, memory_order_acquire)) {
                break;
            }
            written += ga_rb_write(&eng->rb, buf + written, samples - written);
            if (written < samples) {
                usleep(2000);
            }
        }
    }
    return NULL;
}

static int ensure_audio_units(ga_engine *eng) {
    if (eng->au_initialized) return 0;

    AudioComponentDescription outDesc = {
        kAudioUnitType_Output,
        kAudioUnitSubType_DefaultOutput,
        kAudioUnitManufacturer_Apple,
        0, 0
    };
    AudioComponent outComp = AudioComponentFindNext(NULL, &outDesc);
    if (!outComp) return -1;
    OSStatus err = AudioComponentInstanceNew(outComp, &eng->output_unit);
    if (err != noErr) return (int)err;

    AudioComponentDescription pitchDesc = {
        kAudioUnitType_FormatConverter,
        kAudioUnitSubType_NewTimePitch,
        kAudioUnitManufacturer_Apple,
        0, 0
    };
    AudioComponent pitchComp = AudioComponentFindNext(NULL, &pitchDesc);
    if (!pitchComp) {
        AudioComponentInstanceDispose(eng->output_unit);
        eng->output_unit = NULL;
        return -1;
    }
    err = AudioComponentInstanceNew(pitchComp, &eng->pitch_unit);
    if (err != noErr) {
        AudioComponentInstanceDispose(eng->output_unit);
        eng->output_unit = NULL;
        return (int)err;
    }

    AudioStreamBasicDescription auFmt;
    memset(&auFmt, 0, sizeof(auFmt));
    auFmt.mSampleRate = GA_OUTPUT_RATE;
    auFmt.mFormatID = kAudioFormatLinearPCM;
    auFmt.mFormatFlags = kAudioFormatFlagIsFloat | kAudioFormatFlagIsNonInterleaved | kAudioFormatFlagIsPacked;
    auFmt.mBitsPerChannel = 32;
    auFmt.mChannelsPerFrame = GA_OUTPUT_CHANNELS;
    auFmt.mFramesPerPacket = 1;
    auFmt.mBytesPerFrame = 4;
    auFmt.mBytesPerPacket = 4;

    AudioUnitSetProperty(eng->pitch_unit, kAudioUnitProperty_StreamFormat, kAudioUnitScope_Input, 0, &auFmt, sizeof(auFmt));
    AudioUnitSetProperty(eng->pitch_unit, kAudioUnitProperty_StreamFormat, kAudioUnitScope_Output, 0, &auFmt, sizeof(auFmt));
    AudioUnitSetProperty(eng->output_unit, kAudioUnitProperty_StreamFormat, kAudioUnitScope_Input, 0, &auFmt, sizeof(auFmt));

    AURenderCallbackStruct cb;
    cb.inputProc = render_callback;
    cb.inputProcRefCon = eng;
    err = AudioUnitSetProperty(eng->pitch_unit, kAudioUnitProperty_SetRenderCallback, kAudioUnitScope_Input, 0, &cb, sizeof(cb));
    if (err != noErr) {
        AudioComponentInstanceDispose(eng->pitch_unit);
        AudioComponentInstanceDispose(eng->output_unit);
        eng->pitch_unit = NULL;
        eng->output_unit = NULL;
        return (int)err;
    }

    AudioUnitConnection conn;
    conn.sourceAudioUnit = eng->pitch_unit;
    conn.sourceOutputNumber = 0;
    conn.destInputNumber = 0;
    err = AudioUnitSetProperty(eng->output_unit, kAudioUnitProperty_MakeConnection, kAudioUnitScope_Input, 0, &conn, sizeof(conn));
    if (err != noErr) {
        AudioComponentInstanceDispose(eng->pitch_unit);
        AudioComponentInstanceDispose(eng->output_unit);
        eng->pitch_unit = NULL;
        eng->output_unit = NULL;
        return (int)err;
    }

    err = AudioUnitInitialize(eng->pitch_unit);
    if (err != noErr) {
        AudioComponentInstanceDispose(eng->pitch_unit);
        AudioComponentInstanceDispose(eng->output_unit);
        eng->pitch_unit = NULL;
        eng->output_unit = NULL;
        return (int)err;
    }
    err = AudioUnitInitialize(eng->output_unit);
    if (err != noErr) {
        AudioUnitUninitialize(eng->pitch_unit);
        AudioComponentInstanceDispose(eng->pitch_unit);
        AudioComponentInstanceDispose(eng->output_unit);
        eng->pitch_unit = NULL;
        eng->output_unit = NULL;
        return (int)err;
    }

    // Apply any playback rate configured prior to AudioUnit initialization.
    float initialRate = atomic_load_explicit(&eng->rate, memory_order_relaxed);
    AudioUnitSetParameter(eng->pitch_unit, kNewTimePitchParam_Rate, kAudioUnitScope_Global, 0, initialRate, 0);

    eng->au_initialized = 1;
    return 0;
}

ga_engine *ga_engine_new(void) {
    ga_engine *eng = (ga_engine *)calloc(1, sizeof(ga_engine));
    if (!eng) return NULL;
    if (ga_rb_init(&eng->rb, GA_RINGBUF_SAMPLES) != 0) {
        free(eng);
        return NULL;
    }
    pthread_mutex_init(&eng->mu, NULL);
    atomic_store(&eng->state, GA_STATE_STOPPED);
    atomic_store(&eng->volume, 0.7f);
    atomic_store(&eng->rate, 1.0f);
    return eng;
}

int ga_engine_stop(ga_engine *eng) {
    if (!eng) return -1;
    atomic_store_explicit(&eng->stop_requested, 1, memory_order_release);
    atomic_store_explicit(&eng->state, GA_STATE_STOPPED, memory_order_release);

    if (eng->au_initialized) {
        AudioOutputUnitStop(eng->output_unit);
    }
    if (eng->decoder_running) {
        pthread_join(eng->decoder_thread, NULL);
        eng->decoder_running = 0;
    }
    pthread_mutex_lock(&eng->mu);
    if (eng->ext_file) {
        ExtAudioFileDispose(eng->ext_file);
        eng->ext_file = NULL;
    }
    pthread_mutex_unlock(&eng->mu);
    ga_rb_clear(&eng->rb);
    atomic_store(&eng->played_frames, 0);
    return 0;
}

void ga_engine_free(ga_engine *eng) {
    if (!eng) return;
    ga_engine_stop(eng);
    if (eng->au_initialized) {
        AudioUnitUninitialize(eng->output_unit);
        AudioUnitUninitialize(eng->pitch_unit);
        AudioComponentInstanceDispose(eng->output_unit);
        AudioComponentInstanceDispose(eng->pitch_unit);
        eng->au_initialized = 0;
    }
    pthread_mutex_destroy(&eng->mu);
    ga_rb_free(&eng->rb);
    free(eng);
}

int ga_engine_play(ga_engine *eng, const char *path, double start_sec) {
    if (!eng || !path) return -1;
    ga_engine_stop(eng);

    if (ensure_audio_units(eng) != 0) {
        return -2;
    }

    CFURLRef url = create_file_url(path);
    if (!url) return -3;
    ExtAudioFileRef file = NULL;
    OSStatus err = ExtAudioFileOpenURL(url, &file);
    CFRelease(url);
    if (err != noErr || !file) return (int)err;

    AudioStreamBasicDescription srcFmt;
    UInt32 propSize = sizeof(srcFmt);
    ExtAudioFileGetProperty(file, kExtAudioFileProperty_FileDataFormat, &propSize, &srcFmt);
    SInt64 totalFrames = 0;
    propSize = sizeof(totalFrames);
    ExtAudioFileGetProperty(file, kExtAudioFileProperty_FileLengthFrames, &propSize, &totalFrames);

    AudioStreamBasicDescription clientFmt;
    memset(&clientFmt, 0, sizeof(clientFmt));
    clientFmt.mSampleRate = GA_OUTPUT_RATE;
    clientFmt.mFormatID = kAudioFormatLinearPCM;
    clientFmt.mFormatFlags = kAudioFormatFlagIsFloat | kAudioFormatFlagIsPacked;
    clientFmt.mBitsPerChannel = 32;
    clientFmt.mChannelsPerFrame = GA_OUTPUT_CHANNELS;
    clientFmt.mFramesPerPacket = 1;
    clientFmt.mBytesPerFrame = GA_OUTPUT_CHANNELS * sizeof(float);
    clientFmt.mBytesPerPacket = clientFmt.mBytesPerFrame;

    err = ExtAudioFileSetProperty(file, kExtAudioFileProperty_ClientDataFormat, sizeof(clientFmt), &clientFmt);
    if (err != noErr) {
        ExtAudioFileDispose(file);
        return (int)err;
    }

    if (start_sec > 0 && srcFmt.mSampleRate > 0) {
        ExtAudioFileSeek(file, (SInt64)(start_sec * srcFmt.mSampleRate));
    }

    pthread_mutex_lock(&eng->mu);
    eng->ext_file = file;
    eng->file_sample_rate = srcFmt.mSampleRate;
    eng->file_total_frames = totalFrames;
    eng->duration_sec = (srcFmt.mSampleRate > 0 && totalFrames > 0) ? ((double)totalFrames / srcFmt.mSampleRate) : 0.0;
    pthread_mutex_unlock(&eng->mu);

    atomic_store(&eng->stop_requested, 0);
    atomic_store(&eng->eof_reached, 0);
    atomic_store(&eng->seek_requested, 0);
    atomic_store(&eng->flush_pending, 0);
    atomic_store(&eng->played_frames, (int64_t)(start_sec * GA_OUTPUT_RATE));
    atomic_store(&eng->state, GA_STATE_PLAYING);

    if (pthread_create(&eng->decoder_thread, NULL, decoder_loop, eng) != 0) {
        ga_engine_stop(eng);
        return -4;
    }
    eng->decoder_running = 1;

    // Brief prefill so initial AudioUnit render starts with buffered audio.
    usleep(20000);
    err = AudioOutputUnitStart(eng->output_unit);
    if (err != noErr) {
        ga_engine_stop(eng);
        return (int)err;
    }
    return 0;
}

int ga_engine_pause(ga_engine *eng) {
    if (!eng) return -1;
    if (atomic_load(&eng->state) == GA_STATE_PLAYING) {
        atomic_store(&eng->state, GA_STATE_PAUSED);
    }
    return 0;
}

int ga_engine_resume(ga_engine *eng) {
    if (!eng) return -1;
    if (atomic_load(&eng->state) == GA_STATE_PAUSED) {
        atomic_store(&eng->state, GA_STATE_PLAYING);
    }
    return 0;
}

int ga_engine_seek(ga_engine *eng, double sec) {
    if (!eng) return -1;
    if (sec < 0) sec = 0;
    pthread_mutex_lock(&eng->mu);
    double sr = eng->file_sample_rate;
    pthread_mutex_unlock(&eng->mu);
    if (sr <= 0) return -1;
    atomic_store_explicit(&eng->seek_target_frame, (int64_t)(sec * sr), memory_order_release);
    atomic_store_explicit(&eng->seek_requested, 1, memory_order_release);
    return 0;
}

int ga_engine_set_volume(ga_engine *eng, float volume_0_to_1) {
    if (!eng) return -1;
    if (volume_0_to_1 < 0.0f) volume_0_to_1 = 0.0f;
    if (volume_0_to_1 > 1.0f) volume_0_to_1 = 1.0f;
    atomic_store_explicit(&eng->volume, volume_0_to_1, memory_order_relaxed);
    return 0;
}

int ga_engine_set_rate(ga_engine *eng, float rate) {
    if (!eng) return -1;
    if (rate < 0.5f) rate = 0.5f;
    if (rate > 2.0f) rate = 2.0f;
    atomic_store_explicit(&eng->rate, rate, memory_order_relaxed);
    if (eng->au_initialized) {
        AudioUnitSetParameter(eng->pitch_unit, kNewTimePitchParam_Rate, kAudioUnitScope_Global, 0, rate, 0);
    }
    return 0;
}

int ga_engine_get_state(ga_engine *eng, int *out_state, double *out_pos_sec, double *out_dur_sec, float *out_vol, float *out_rate) {
    if (!eng) return -1;
    if (out_state) *out_state = atomic_load(&eng->state);
    if (out_pos_sec) *out_pos_sec = (double)atomic_load(&eng->played_frames) / GA_OUTPUT_RATE;
    if (out_dur_sec) {
        pthread_mutex_lock(&eng->mu);
        *out_dur_sec = eng->duration_sec;
        pthread_mutex_unlock(&eng->mu);
    }
    if (out_vol) *out_vol = atomic_load(&eng->volume);
    if (out_rate) *out_rate = atomic_load(&eng->rate);
    return 0;
}
