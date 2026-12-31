#ifndef GHOSTAUDIO_RINGBUF_H
#define GHOSTAUDIO_RINGBUF_H

#include <stddef.h>
#include <stdatomic.h>

typedef struct {
    float *data;
    size_t capacity; // power of two in float samples
    size_t mask;
    _Atomic size_t write_pos;
    _Atomic size_t read_pos;
    _Atomic size_t underruns;
} ga_ringbuf;

int ga_rb_init(ga_ringbuf *rb, size_t capacity_pow2);
void ga_rb_free(ga_ringbuf *rb);
void ga_rb_clear(ga_ringbuf *rb);
size_t ga_rb_available_read(const ga_ringbuf *rb);
size_t ga_rb_available_write(const ga_ringbuf *rb);
size_t ga_rb_write(ga_ringbuf *rb, const float *src, size_t count);
size_t ga_rb_read(ga_ringbuf *rb, float *dst, size_t count);
size_t ga_rb_underruns(const ga_ringbuf *rb);

#endif
