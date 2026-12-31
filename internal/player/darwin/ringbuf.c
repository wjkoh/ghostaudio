#include "ringbuf.h"
#include <stdlib.h>
#include <string.h>

int ga_rb_init(ga_ringbuf *rb, size_t capacity_pow2) {
    if (!rb || capacity_pow2 == 0 || (capacity_pow2 & (capacity_pow2 - 1)) != 0) {
        return -1;
    }
    rb->data = (float *)calloc(capacity_pow2, sizeof(float));
    if (!rb->data) {
        return -1;
    }
    rb->capacity = capacity_pow2;
    rb->mask = capacity_pow2 - 1;
    atomic_store_explicit(&rb->write_pos, 0, memory_order_relaxed);
    atomic_store_explicit(&rb->read_pos, 0, memory_order_relaxed);
    atomic_store_explicit(&rb->underruns, 0, memory_order_relaxed);
    return 0;
}

void ga_rb_free(ga_ringbuf *rb) {
    if (!rb) return;
    free(rb->data);
    rb->data = NULL;
    rb->capacity = 0;
    rb->mask = 0;
}

void ga_rb_clear(ga_ringbuf *rb) {
    if (!rb) return;
    size_t w = atomic_load_explicit(&rb->write_pos, memory_order_acquire);
    atomic_store_explicit(&rb->read_pos, w, memory_order_release);
}

size_t ga_rb_available_read(const ga_ringbuf *rb) {
    size_t w = atomic_load_explicit(&rb->write_pos, memory_order_acquire);
    size_t r = atomic_load_explicit(&rb->read_pos, memory_order_acquire);
    return w - r;
}

size_t ga_rb_available_write(const ga_ringbuf *rb) {
    return rb->capacity - ga_rb_available_read(rb);
}

size_t ga_rb_write(ga_ringbuf *rb, const float *src, size_t count) {
    size_t w = atomic_load_explicit(&rb->write_pos, memory_order_relaxed);
    size_t r = atomic_load_explicit(&rb->read_pos, memory_order_acquire);
    size_t avail = rb->capacity - (w - r);
    if (count > avail) {
        count = avail;
    }
    if (count == 0) {
        return 0;
    }
    size_t idx = w & rb->mask;
    size_t first = rb->capacity - idx;
    if (first > count) {
        first = count;
    }
    memcpy(rb->data + idx, src, first * sizeof(float));
    if (count > first) {
        memcpy(rb->data, src + first, (count - first) * sizeof(float));
    }
    atomic_store_explicit(&rb->write_pos, w + count, memory_order_release);
    return count;
}

size_t ga_rb_read(ga_ringbuf *rb, float *dst, size_t count) {
    size_t r = atomic_load_explicit(&rb->read_pos, memory_order_relaxed);
    size_t w = atomic_load_explicit(&rb->write_pos, memory_order_acquire);
    size_t avail = w - r;
    if (count > avail) {
        if (avail == 0 && count > 0) {
            atomic_fetch_add_explicit(&rb->underruns, 1, memory_order_relaxed);
        }
        count = avail;
    }
    if (count == 0) {
        return 0;
    }
    size_t idx = r & rb->mask;
    size_t first = rb->capacity - idx;
    if (first > count) {
        first = count;
    }
    memcpy(dst, rb->data + idx, first * sizeof(float));
    if (count > first) {
        memcpy(dst + first, rb->data, (count - first) * sizeof(float));
    }
    atomic_store_explicit(&rb->read_pos, r + count, memory_order_release);
    return count;
}

size_t ga_rb_underruns(const ga_ringbuf *rb) {
    return atomic_load_explicit(&rb->underruns, memory_order_relaxed);
}
