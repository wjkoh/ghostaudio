#ifndef GHOSTAUDIO_ENGINE_DARWIN_H
#define GHOSTAUDIO_ENGINE_DARWIN_H

#include <stdint.h>
#include <stddef.h>

typedef struct {
    char codec[16];
    int sample_rate_hz;
    int bit_depth;
    int channels;
    double duration_sec;
} ga_audio_info;

typedef struct {
    char uid[128];
    char name[128];
    uint32_t device_id;
    int is_default;
} ga_output_device;

typedef struct ga_engine ga_engine;

int ga_probe_file(const char *path, ga_audio_info *out_info);
int ga_list_output_devices(ga_output_device *out_devices, int max_devices);
int ga_slice_clip_wav(const char *in_path, const char *out_path, double start_sec, double end_sec);
int ga_slice_clip_aac(const char *in_path, const char *out_path, double start_sec, double end_sec, int target_rate_hz, int target_channels);

ga_engine *ga_engine_new(void);
void ga_engine_free(ga_engine *eng);
int ga_engine_play(ga_engine *eng, const char *path, double start_sec);
int ga_engine_pause(ga_engine *eng);
int ga_engine_resume(ga_engine *eng);
int ga_engine_stop(ga_engine *eng);
int ga_engine_seek(ga_engine *eng, double sec);
int ga_engine_set_volume(ga_engine *eng, float volume_0_to_1);
int ga_engine_set_rate(ga_engine *eng, float rate);
int ga_engine_get_state(ga_engine *eng, int *out_state, double *out_pos_sec, double *out_dur_sec, float *out_vol, float *out_rate);

#endif
