#ifndef GHOSTAUDIO_CHAPTERS_DARWIN_H
#define GHOSTAUDIO_CHAPTERS_DARWIN_H

typedef struct {
    char title[256];
    double start_sec;
    double end_sec;
} ga_chapter;

int ga_read_chapters(const char *path, ga_chapter *out_chapters, int max_chapters);
int ga_export_clip_m4a(const char *in_path, const char *out_path, double start_sec, double end_sec);

#endif
