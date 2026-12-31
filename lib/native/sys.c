/* Minimal portable C runtime shim for bitter_logs:
 * 1. libzstd compression/decompression with explicit windowLog (up to 27 = 128 MiB)
 *    and long-distance matching (LDM).
 * 2. Zero-disk incremental SQLite snapshot capture using official sqlite3_backup
 *    into a minimal callback VFS ("bl_capture_vfs") + PRAGMA integrity_check.
 * 3. Atomic no-clobber file publication (link + unlink temp).
 * 4. POSIX symlink creation, chmod, statvfs, and kernel process RSS/CPU telemetry.
 */
#define _POSIX_C_SOURCE 200809L
#define _XOPEN_SOURCE 700
#define _DEFAULT_SOURCE 1
#define _DARWIN_C_SOURCE 1

#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <sqlite3.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/file.h>
#include <sys/resource.h>
#include <sys/stat.h>
#include <sys/statvfs.h>
#include <time.h>
#include <unistd.h>
#include <zstd.h>

#ifdef __APPLE__
#include <mach/mach.h>
#endif

static int copy_path(char out[PATH_MAX], const uint8_t *s, size_t n) {
    if (!s || n == 0 || n >= PATH_MAX) {
        return -1;
    }
    if (memchr(s, 0, n) != NULL) {
        return -1;
    }
    memcpy(out, s, n);
    out[n] = '\0';
    return 0;
}

/* ---------- 1. libzstd with explicit windowLog (up to 27 = 128 MiB) ---------- */

int64_t bl_zstd_compress_bound(uint64_t src_len) {
    size_t b = ZSTD_compressBound((size_t)src_len);
    if (ZSTD_isError(b)) {
        return -1;
    }
    return (int64_t)b;
}

int64_t bl_zstd_compress(
    const uint8_t *src, size_t src_len,
    uint8_t *dst, size_t dst_cap,
    int32_t level, int32_t window_log
) {
    ZSTD_CCtx *cctx = ZSTD_createCCtx();
    if (!cctx) {
        return -1;
    }
    size_t rc = ZSTD_CCtx_setParameter(cctx, ZSTD_c_compressionLevel, level);
    if (ZSTD_isError(rc)) {
        ZSTD_freeCCtx(cctx);
        return -2;
    }
    if (window_log >= 24) {
        rc = ZSTD_CCtx_setParameter(cctx, ZSTD_c_enableLongDistanceMatching, 1);
        if (ZSTD_isError(rc)) {
            ZSTD_freeCCtx(cctx);
            return -3;
        }
    }
    if (window_log >= 10 && window_log <= 27) {
        rc = ZSTD_CCtx_setParameter(cctx, ZSTD_c_windowLog, window_log);
        if (ZSTD_isError(rc)) {
            ZSTD_freeCCtx(cctx);
            return -4;
        }
    }
    rc = ZSTD_CCtx_setParameter(cctx, ZSTD_c_checksumFlag, 1);
    if (ZSTD_isError(rc)) {
        ZSTD_freeCCtx(cctx);
        return -5;
    }
    size_t out_len = ZSTD_compress2(cctx, dst, dst_cap, src, src_len);
    ZSTD_freeCCtx(cctx);
    if (ZSTD_isError(out_len)) {
        return -6;
    }
    return (int64_t)out_len;
}

int64_t bl_zstd_content_size(const uint8_t *src, size_t src_len) {
    unsigned long long sz = ZSTD_getFrameContentSize(src, src_len);
    if (sz == ZSTD_CONTENTSIZE_ERROR || sz == ZSTD_CONTENTSIZE_UNKNOWN) {
        return -1;
    }
    if (sz > (unsigned long long)INT64_MAX) {
        return -1;
    }
    return (int64_t)sz;
}

int64_t bl_zstd_decompress(
    const uint8_t *src, size_t src_len,
    uint8_t *dst, size_t dst_cap,
    int32_t max_window_log
) {
    ZSTD_DCtx *dctx = ZSTD_createDCtx();
    if (!dctx) {
        return -1;
    }
    if (max_window_log >= 10 && max_window_log <= 27) {
        size_t rc = ZSTD_DCtx_setParameter(dctx, ZSTD_d_windowLogMax, max_window_log);
        if (ZSTD_isError(rc)) {
            ZSTD_freeDCtx(dctx);
            return -2;
        }
    }
    size_t out_len = ZSTD_decompressDCtx(dctx, dst, dst_cap, src, src_len);
    ZSTD_freeDCtx(dctx);
    if (ZSTD_isError(out_len)) {
        return -3;
    }
    return (int64_t)out_len;
}

typedef struct BlZstdStreamBuf {
    uint8_t *data;
    size_t len;
} BlZstdStreamBuf;

/* Streaming zstd decompression supporting frames without a declared content size
 * (ZSTD_CONTENTSIZE_UNKNOWN) and multi-frame zstd streams, bounded by max_out.
 * Writes decompressed length into out_len[0] and returns handle (or 0 on error).
 */
uint64_t bl_zstd_decompress_stream_open(
    const uint8_t *src, size_t src_len,
    int32_t max_window_log,
    uint64_t max_out,
    uint64_t *out_len, size_t out_len_cap
) {
    if (!src || !out_len || out_len_cap < 1) {
        return 0;
    }
    ZSTD_DCtx *dctx = ZSTD_createDCtx();
    if (!dctx) return 0;
    if (max_window_log >= 10 && max_window_log <= 27) {
        if (ZSTD_isError(ZSTD_DCtx_setParameter(dctx, ZSTD_d_windowLogMax, max_window_log))) {
            ZSTD_freeDCtx(dctx);
            return 0;
        }
    }

    size_t cap = 65536;
    if (cap > (size_t)max_out && max_out > 0) cap = (size_t)max_out;
    uint8_t *buf = (uint8_t *)malloc(cap > 0 ? cap : 1);
    if (!buf) {
        ZSTD_freeDCtx(dctx);
        return 0;
    }
    size_t used = 0;

    ZSTD_inBuffer in = { src, src_len, 0 };
    size_t last_rc = 1;
    while (in.pos < in.size) {
        if (used == cap) {
            if (used >= (size_t)max_out) {
                free(buf);
                ZSTD_freeDCtx(dctx);
                return 0;
            }
            size_t next_cap = cap * 2;
            if (next_cap < cap || next_cap > (size_t)max_out) {
                next_cap = (size_t)max_out;
            }
            uint8_t *nb = (uint8_t *)realloc(buf, next_cap);
            if (!nb) {
                free(buf);
                ZSTD_freeDCtx(dctx);
                return 0;
            }
            buf = nb;
            cap = next_cap;
        }
        ZSTD_outBuffer out = { buf + used, cap - used, 0 };
        last_rc = ZSTD_decompressStream(dctx, &out, &in);
        if (ZSTD_isError(last_rc)) {
            free(buf);
            ZSTD_freeDCtx(dctx);
            return 0;
        }
        used += out.pos;
        if (out.pos == 0 && in.pos < in.size && used >= (size_t)max_out) {
            free(buf);
            ZSTD_freeDCtx(dctx);
            return 0;
        }
    }
    ZSTD_freeDCtx(dctx);
    if (last_rc != 0) {
        free(buf);
        return 0;
    }

    BlZstdStreamBuf *sb = (BlZstdStreamBuf *)malloc(sizeof(BlZstdStreamBuf));
    if (!sb) {
        free(buf);
        return 0;
    }
    sb->data = buf;
    sb->len = used;
    out_len[0] = (uint64_t)used;
    return (uint64_t)(uintptr_t)sb;
}

int32_t bl_zstd_decompress_stream_take(uint64_t handle, uint8_t *dst, size_t dst_cap) {
    BlZstdStreamBuf *sb = (BlZstdStreamBuf *)(uintptr_t)handle;
    if (!sb) return -1;
    int rc = 0;
    if (sb->len > dst_cap) {
        rc = -1;
    } else if (sb->len > 0) {
        memcpy(dst, sb->data, sb->len);
    }
    free(sb->data);
    free(sb);
    return rc;
}

typedef struct BlZstdStream {
    ZSTD_DCtx *dctx;
    size_t last_rc;
    int saw_any_input;
    int failed;
} BlZstdStream;

/* Incremental push/pull streaming Zstd decoder with ZERO input-file copy and
 * ZERO upper output-size limit. Supports multi-frame streams, empty leading
 * frames, and unknown content sizes so multi-GiB `.jsonl.zst` files stream
 * chunk-by-chunk directly from archive packs in O(1) RAM.
 */
uint64_t bl_zstd_stream_open(int32_t max_window_log) {
    ZSTD_DCtx *dctx = ZSTD_createDCtx();
    if (!dctx) return 0;
    if (max_window_log >= 10 && max_window_log <= 27) {
        if (ZSTD_isError(ZSTD_DCtx_setParameter(dctx, ZSTD_d_windowLogMax, max_window_log))) {
            ZSTD_freeDCtx(dctx);
            return 0;
        }
    }
    BlZstdStream *s = (BlZstdStream *)calloc(1, sizeof(BlZstdStream));
    if (!s) {
        ZSTD_freeDCtx(dctx);
        return 0;
    }
    s->dctx = dctx;
    s->last_rc = 1;
    return (uint64_t)(uintptr_t)s;
}

/* Decompresses from `src[0..src_len)` into `dst[0..dst_cap)`.
 * Writes bytes consumed from `src` into `consumed_out[0]`.
 * Returns bytes written to `dst` (>= 0), or -1 on error.
 */
int64_t bl_zstd_stream_decompress(
    uint64_t handle,
    const uint8_t *src, size_t src_len,
    uint64_t *consumed_out, size_t consumed_cap,
    uint8_t *dst, size_t dst_cap
) {
    BlZstdStream *s = (BlZstdStream *)(uintptr_t)handle;
    if (!s || !s->dctx || !consumed_out || consumed_cap < 1 || !dst || dst_cap == 0) {
        return -1;
    }
    if (s->failed) return -1;
    consumed_out[0] = 0;
    if (src_len == 0 && (!s->saw_any_input || s->last_rc == 0)) return 0;
    ZSTD_inBuffer in = { src_len > 0 ? src : NULL, src_len, 0 };
    ZSTD_outBuffer out = { dst, dst_cap, 0 };
    size_t rc = ZSTD_decompressStream(s->dctx, &out, &in);
    if (ZSTD_isError(rc)) {
        s->failed = 1;
        return -1;
    }
    if (src_len > 0) {
        s->saw_any_input = 1;
    }
    s->last_rc = rc;
    consumed_out[0] = (uint64_t)in.pos;
    return (int64_t)out.pos;
}

/* Returns 0 iff at least one byte was fed and every Zstd frame completed cleanly. */
int32_t bl_zstd_stream_finish(uint64_t handle) {
    BlZstdStream *s = (BlZstdStream *)(uintptr_t)handle;
    if (!s || s->failed || !s->saw_any_input || s->last_rc != 0) {
        return -1;
    }
    return 0;
}

void bl_zstd_stream_close(uint64_t handle) {
    BlZstdStream *s = (BlZstdStream *)(uintptr_t)handle;
    if (!s) return;
    if (s->dctx) ZSTD_freeDCtx(s->dctx);
    free(s);
}

typedef struct BlZstdCStream {
    ZSTD_CCtx *cctx;
    int fd;
    uint8_t *out_buf;
    size_t out_cap;
    int failed;
} BlZstdCStream;

static int write_all_fd(int fd, const uint8_t *buf, size_t n) {
    size_t done = 0;
    while (done < n) {
        ssize_t w = write(fd, buf + done, n - done);
        if (w < 0) {
            if (errno == EINTR) continue;
            return -1;
        }
        if (w == 0) return -1;
        done += (size_t)w;
    }
    return 0;
}

uint64_t bl_zstd_cstream_open(const uint8_t *path_s, size_t path_n, int32_t level) {
    char p[PATH_MAX];
    if (copy_path(p, path_s, path_n) != 0) return 0;
    ZSTD_CCtx *cctx = ZSTD_createCCtx();
    if (!cctx) return 0;
    if (ZSTD_isError(ZSTD_CCtx_setParameter(cctx, ZSTD_c_compressionLevel, level)) ||
        ZSTD_isError(ZSTD_CCtx_setParameter(cctx, ZSTD_c_checksumFlag, 1))) {
        ZSTD_freeCCtx(cctx);
        return 0;
    }
    size_t out_cap = ZSTD_CStreamOutSize();
    if (out_cap < 65536) out_cap = 65536;
    uint8_t *out_buf = (uint8_t *)malloc(out_cap);
    if (!out_buf) {
        ZSTD_freeCCtx(cctx);
        return 0;
    }
    int fd = open(p, O_CREAT | O_WRONLY | O_TRUNC | O_NOFOLLOW, 0600);
    if (fd < 0) {
        free(out_buf);
        ZSTD_freeCCtx(cctx);
        return 0;
    }
    BlZstdCStream *cs = (BlZstdCStream *)calloc(1, sizeof(BlZstdCStream));
    if (!cs) {
        close(fd);
        free(out_buf);
        ZSTD_freeCCtx(cctx);
        return 0;
    }
    cs->cctx = cctx;
    cs->fd = fd;
    cs->out_buf = out_buf;
    cs->out_cap = out_cap;
    return (uint64_t)(uintptr_t)cs;
}

int32_t bl_zstd_cstream_write(uint64_t handle, const uint8_t *src, size_t src_len) {
    BlZstdCStream *cs = (BlZstdCStream *)(uintptr_t)handle;
    if (!cs || cs->failed || !cs->cctx || cs->fd < 0) return -1;
    if (src_len == 0) return 0;
    ZSTD_inBuffer in = { src, src_len, 0 };
    while (in.pos < in.size) {
        ZSTD_outBuffer out = { cs->out_buf, cs->out_cap, 0 };
        size_t rc = ZSTD_compressStream2(cs->cctx, &out, &in, ZSTD_e_continue);
        if (ZSTD_isError(rc)) {
            cs->failed = 1;
            return -1;
        }
        if (out.pos > 0 && write_all_fd(cs->fd, cs->out_buf, out.pos) != 0) {
            cs->failed = 1;
            return -1;
        }
    }
    return 0;
}

int32_t bl_zstd_cstream_finish_close(uint64_t handle) {
    BlZstdCStream *cs = (BlZstdCStream *)(uintptr_t)handle;
    if (!cs) return -1;
    int rc = cs->failed ? -1 : 0;
    if (rc == 0) {
        ZSTD_inBuffer in = { NULL, 0, 0 };
        for (;;) {
            ZSTD_outBuffer out = { cs->out_buf, cs->out_cap, 0 };
            size_t rem = ZSTD_compressStream2(cs->cctx, &out, &in, ZSTD_e_end);
            if (ZSTD_isError(rem)) {
                rc = -1;
                break;
            }
            if (out.pos > 0 && write_all_fd(cs->fd, cs->out_buf, out.pos) != 0) {
                rc = -1;
                break;
            }
            if (rem == 0) break;
        }
    }
    if (rc == 0) {
#ifdef F_FULLFSYNC
        if (fcntl(cs->fd, F_FULLFSYNC) != 0 && fsync(cs->fd) != 0) rc = -1;
#else
        if (fsync(cs->fd) != 0) rc = -1;
#endif
    }
    if (cs->fd >= 0 && close(cs->fd) != 0) rc = -1;
    if (cs->cctx) ZSTD_freeCCtx(cs->cctx);
    free(cs->out_buf);
    free(cs);
    return rc;
}

void bl_zstd_cstream_abort(uint64_t handle) {
    BlZstdCStream *cs = (BlZstdCStream *)(uintptr_t)handle;
    if (!cs) return;
    if (cs->fd >= 0) close(cs->fd);
    if (cs->cctx) ZSTD_freeCCtx(cs->cctx);
    free(cs->out_buf);
    free(cs);
}

/* ---------- 2. Zero-disk incremental SQLite snapshot VFS ---------- */

typedef struct BlSqliteSnap {
    sqlite3 *src;
    sqlite3 *dst;
    sqlite3_backup *backup;
    uint32_t page_size;
    int in_read_tx;
    int used_immutable;
    int restarted;
    int has_stepped;
    int prev_remaining;
    int initial_total;
    char src_path[PATH_MAX];
    dev_t imm_dev;
    ino_t imm_ino;
    off_t imm_size;
    int64_t imm_mtime_ns;
    int64_t imm_ctime_ns;
    uint8_t imm_hdr[100];
    uint64_t *step_page_nos;
    uint8_t *step_buf;
    size_t cap_pages;
    size_t written_pages;
    int oom;
    sqlite3_vfs vfs;
    char vfs_name[64];
} BlSqliteSnap;

typedef struct BlMemFile {
    sqlite3_file base;
    BlSqliteSnap *snap;
    int is_main_db;
    sqlite3_int64 file_size;
    uint8_t header_page[65536];
    size_t header_len;
} BlMemFile;

static int bl_mem_close(sqlite3_file *id) {
    (void)id;
    return SQLITE_OK;
}

static int bl_mem_read(sqlite3_file *id, void *buf, int amt, sqlite3_int64 off) {
    BlMemFile *f = (BlMemFile *)id;
    if (off >= 0 && (size_t)off < f->header_len) {
        size_t avail = f->header_len - (size_t)off;
        size_t n = (size_t)amt < avail ? (size_t)amt : avail;
        memcpy(buf, f->header_page + off, n);
        if (n < (size_t)amt) {
            memset((uint8_t *)buf + n, 0, (size_t)amt - n);
            return SQLITE_IOERR_SHORT_READ;
        }
        return SQLITE_OK;
    }
    memset(buf, 0, (size_t)amt);
    return SQLITE_IOERR_SHORT_READ;
}

static int bl_mem_write(sqlite3_file *id, const void *buf, int amt, sqlite3_int64 off) {
    BlMemFile *f = (BlMemFile *)id;
    BlSqliteSnap *s = f->snap;
    if (!s || amt <= 0 || off < 0) {
        return SQLITE_IOERR_WRITE;
    }
    if (off + amt > f->file_size) {
        f->file_size = off + amt;
    }
    if (off == 0 && (size_t)amt <= sizeof(f->header_page)) {
        memcpy(f->header_page, buf, (size_t)amt);
        f->header_len = (size_t)amt;
    }
    if (f->is_main_db && s->page_size > 0 && (uint32_t)amt == s->page_size && (off % s->page_size) == 0) {
        if (s->written_pages >= s->cap_pages) {
            size_t new_cap = s->cap_pages == 0 ? 128 : s->cap_pages * 2;
            uint64_t *new_nos = (uint64_t *)realloc(s->step_page_nos, new_cap * sizeof(uint64_t));
            uint8_t *new_buf = (uint8_t *)realloc(s->step_buf, new_cap * (size_t)s->page_size);
            if (!new_nos || !new_buf) {
                if (new_nos) s->step_page_nos = new_nos;
                if (new_buf) s->step_buf = new_buf;
                s->oom = 1;
                return SQLITE_NOMEM;
            }
            s->step_page_nos = new_nos;
            s->step_buf = new_buf;
            s->cap_pages = new_cap;
        }
        uint64_t pno = (uint64_t)(off / s->page_size);
        s->step_page_nos[s->written_pages] = pno;
        memcpy(s->step_buf + (s->written_pages * (size_t)s->page_size), buf, (size_t)amt);
        s->written_pages++;
    }
    return SQLITE_OK;
}

static int bl_mem_truncate(sqlite3_file *id, sqlite3_int64 size) {
    BlMemFile *f = (BlMemFile *)id;
    if (f->is_main_db && f->snap && size < f->file_size) {
        f->snap->restarted = 1;
    }
    f->file_size = size;
    return SQLITE_OK;
}

static int bl_mem_sync(sqlite3_file *id, int flags) {
    (void)id;
    (void)flags;
    return SQLITE_OK;
}

static int bl_mem_filesize(sqlite3_file *id, sqlite3_int64 *pSize) {
    BlMemFile *f = (BlMemFile *)id;
    *pSize = f->file_size;
    return SQLITE_OK;
}

static int bl_mem_lock(sqlite3_file *id, int level) {
    (void)id;
    (void)level;
    return SQLITE_OK;
}

static int bl_mem_unlock(sqlite3_file *id, int level) {
    (void)id;
    (void)level;
    return SQLITE_OK;
}

static int bl_mem_check_reserved(sqlite3_file *id, int *pResOut) {
    (void)id;
    *pResOut = 0;
    return SQLITE_OK;
}

static int bl_mem_file_control(sqlite3_file *id, int op, void *pArg) {
    (void)id;
    (void)op;
    (void)pArg;
    return SQLITE_NOTFOUND;
}

static int bl_mem_sector_size(sqlite3_file *id) {
    (void)id;
    return 4096;
}

static int bl_mem_device_chars(sqlite3_file *id) {
    (void)id;
    return 0;
}

static const sqlite3_io_methods bl_io_methods = {
    1,
    bl_mem_close,
    bl_mem_read,
    bl_mem_write,
    bl_mem_truncate,
    bl_mem_sync,
    bl_mem_filesize,
    bl_mem_lock,
    bl_mem_unlock,
    bl_mem_check_reserved,
    bl_mem_file_control,
    bl_mem_sector_size,
    bl_mem_device_chars
};

static int bl_vfs_open(sqlite3_vfs *vfs, const char *zName, sqlite3_file *id, int flags, int *pOutFlags) {
    (void)zName;
    BlMemFile *f = (BlMemFile *)id;
    memset(f, 0, sizeof(*f));
    f->base.pMethods = &bl_io_methods;
    f->snap = (BlSqliteSnap *)vfs->pAppData;
    f->is_main_db = (flags & SQLITE_OPEN_MAIN_DB) != 0;
    if (pOutFlags) {
        *pOutFlags = flags;
    }
    return SQLITE_OK;
}

static int bl_vfs_delete(sqlite3_vfs *vfs, const char *zName, int syncDir) {
    (void)vfs; (void)zName; (void)syncDir;
    return SQLITE_OK;
}

static int bl_vfs_access(sqlite3_vfs *vfs, const char *zName, int flags, int *pResOut) {
    (void)vfs; (void)zName; (void)flags;
    *pResOut = 0;
    return SQLITE_OK;
}

static int bl_vfs_fullpathname(sqlite3_vfs *vfs, const char *zName, int nOut, char *zOut) {
    (void)vfs;
    snprintf(zOut, (size_t)nOut, "%s", zName ? zName : "snap");
    return SQLITE_OK;
}

static int bl_vfs_randomness(sqlite3_vfs *vfs, int nByte, char *zOut) {
    (void)vfs;
    memset(zOut, 0, (size_t)nByte);
    return nByte;
}

static void bl_sleep_us(int64_t us) {
    if (us <= 0) {
        return;
    }
    struct timespec ts;
    ts.tv_sec = (time_t)(us / 1000000);
    ts.tv_nsec = (long)((us % 1000000) * 1000);
    while (nanosleep(&ts, &ts) == -1 && errno == EINTR) {
    }
}

static int bl_vfs_sleep(sqlite3_vfs *vfs, int microseconds) {
    (void)vfs;
    bl_sleep_us((int64_t)microseconds);
    return microseconds;
}

static int bl_vfs_current_time(sqlite3_vfs *vfs, double *prNow) {
    (void)vfs;
    *prNow = 0.0;
    return SQLITE_OK;
}

static uint64_t bl_vfs_seq = 0;

static int make_immutable_uri(char *out, size_t out_cap, const char *path);

static int is_valid_wal_sidecar_path(const char *path, off_t *size_out) {
    struct stat st;
    if (lstat(path, &st) != 0) return -1; /* does not exist */
    if (!S_ISREG(st.st_mode)) return 0;   /* foreign (e.g. dir or symlink) */
    if (size_out) *size_out = st.st_size;
    if (st.st_size == 0) return 1;
    if (st.st_size < 32) return 0;
    int fd = open(path, O_RDONLY | O_NOFOLLOW);
    if (fd < 0) return 0;
    uint8_t hdr[4];
    ssize_t n = read(fd, hdr, sizeof(hdr));
    close(fd);
    if (n != 4) return 0;
    return (hdr[0] == 0x37 && hdr[1] == 0x7f && hdr[2] == 0x06 &&
            (hdr[3] == 0x82 || hdr[3] == 0x83)) ? 1 : 0;
}

static int is_valid_shm_sidecar_path(const char *path, off_t *size_out) {
    struct stat st;
    if (lstat(path, &st) != 0) return -1;
    if (!S_ISREG(st.st_mode)) return 0;
    if (size_out) *size_out = st.st_size;
    if (st.st_size == 0) return 1;
    if (st.st_size < 32768 || (st.st_size % 32768) != 0) return 0;
    int fd = open(path, O_RDONLY | O_NOFOLLOW);
    if (fd < 0) return 0;
    uint8_t hdr[136];
    ssize_t n = read(fd, hdr, sizeof(hdr));
    close(fd);
    if (n != (ssize_t)sizeof(hdr)) return 0;
    int le_ok = (hdr[0] == 0x18 && hdr[1] == 0xe2 && hdr[2] == 0x2d && hdr[3] == 0x00 &&
                 hdr[48] == 0x18 && hdr[49] == 0xe2 && hdr[50] == 0x2d && hdr[51] == 0x00);
    int be_ok = (hdr[0] == 0x00 && hdr[1] == 0x2d && hdr[2] == 0xe2 && hdr[3] == 0x18 &&
                 hdr[48] == 0x00 && hdr[49] == 0x2d && hdr[50] == 0xe2 && hdr[51] == 0x18);
    if (le_ok || be_ok) return 1;
    int all_zero = 1;
    for (size_t i = 0; i < sizeof(hdr); i++) {
        if (hdr[i] != 0) {
            all_zero = 0;
            break;
        }
    }
    return all_zero ? 1 : 0;
}

static int is_valid_journal_sidecar_path(const char *path, off_t *size_out) {
    struct stat st;
    if (lstat(path, &st) != 0) return -1;
    if (!S_ISREG(st.st_mode)) return 0;
    if (size_out) *size_out = st.st_size;
    if (st.st_size == 0) return 1;
    if (st.st_size < 8) return 0;
    int fd = open(path, O_RDONLY | O_NOFOLLOW);
    if (fd < 0) return 0;
    uint8_t hdr[8];
    ssize_t n = read(fd, hdr, sizeof(hdr));
    close(fd);
    if (n != 8) return 0;
    static const uint8_t jmagic[8] = {0xd9, 0xd5, 0x05, 0xf9, 0x20, 0xa1, 0x63, 0xd7};
    if (memcmp(hdr, jmagic, 8) == 0) return 1;
    if (st.st_size >= 512) {
        int all_zero = 1;
        for (int i = 0; i < 8; i++) {
            if (hdr[i] != 0) {
                all_zero = 0;
                break;
            }
        }
        if (all_zero) return 1;
    }
    return 0;
}

static int has_foreign_sidecar(const char *db_path) {
    char p[PATH_MAX + 16];
    if (snprintf(p, sizeof(p), "%s-wal", db_path) < (int)sizeof(p)) {
        if (is_valid_wal_sidecar_path(p, NULL) == 0) return 1;
    }
    if (snprintf(p, sizeof(p), "%s-shm", db_path) < (int)sizeof(p)) {
        if (is_valid_shm_sidecar_path(p, NULL) == 0) return 1;
    }
    if (snprintf(p, sizeof(p), "%s-journal", db_path) < (int)sizeof(p)) {
        if (is_valid_journal_sidecar_path(p, NULL) == 0) return 1;
    }
    return 0;
}

/* Returns 1 only if the file header has SQLite magic and WAL file-format version bytes (2, 2).
 * Prevents ?immutable=1 fallback from EVER bypassing rollback-journal recovery on a hot -journal.
 */
static int sqlite_header_is_wal_mode(const char *db_path) {
    int fd = open(db_path, O_RDONLY | O_NOFOLLOW);
    if (fd < 0) {
        return 0;
    }
    uint8_t hdr[20];
    ssize_t n = read(fd, hdr, sizeof(hdr));
    close(fd);
    if (n != (ssize_t)sizeof(hdr)) {
        return 0;
    }
    if (memcmp(hdr, "SQLite format 3\0", 16) != 0) {
        return 0;
    }
    return (hdr[18] == 2 && hdr[19] == 2) ? 1 : 0;
}

static int has_any_real_sidecar(const char *db_path) {
    char p[PATH_MAX + 16];
    if (snprintf(p, sizeof(p), "%s-wal", db_path) >= (int)sizeof(p)) return 1;
    if (is_valid_wal_sidecar_path(p, NULL) == 1) return 1;
    if (snprintf(p, sizeof(p), "%s-shm", db_path) >= (int)sizeof(p)) return 1;
    if (is_valid_shm_sidecar_path(p, NULL) == 1) return 1;
    if (snprintf(p, sizeof(p), "%s-journal", db_path) >= (int)sizeof(p)) return 1;
    if (is_valid_journal_sidecar_path(p, NULL) == 1) return 1;
    return 0;
}

static int64_t stat_mtime_ns(const struct stat *st) {
#if defined(__APPLE__)
    return (int64_t)st->st_mtimespec.tv_sec * 1000000000LL + (int64_t)st->st_mtimespec.tv_nsec;
#else
    return (int64_t)st->st_mtim.tv_sec * 1000000000LL + (int64_t)st->st_mtim.tv_nsec;
#endif
}

static int64_t stat_ctime_ns(const struct stat *st) {
#if defined(__APPLE__)
    return (int64_t)st->st_ctimespec.tv_sec * 1000000000LL + (int64_t)st->st_ctimespec.tv_nsec;
#else
    return (int64_t)st->st_ctim.tv_sec * 1000000000LL + (int64_t)st->st_ctim.tv_nsec;
#endif
}

static int record_immutable_guard(BlSqliteSnap *s, const char *db_path) {
    struct stat st;
    if (lstat(db_path, &st) != 0 || !S_ISREG(st.st_mode) || st.st_size < 100) {
        return 0;
    }
    int fd = open(db_path, O_RDONLY | O_NOFOLLOW);
    if (fd < 0) return 0;
    ssize_t n = read(fd, s->imm_hdr, sizeof(s->imm_hdr));
    close(fd);
    if (n != (ssize_t)sizeof(s->imm_hdr)) return 0;
    s->imm_dev = st.st_dev;
    s->imm_ino = st.st_ino;
    s->imm_size = st.st_size;
    s->imm_mtime_ns = stat_mtime_ns(&st);
    s->imm_ctime_ns = stat_ctime_ns(&st);
    return 1;
}

static int verify_immutable_guard(const BlSqliteSnap *s) {
    if (has_any_real_sidecar(s->src_path)) {
        return 0;
    }
    struct stat st;
    if (lstat(s->src_path, &st) != 0 || !S_ISREG(st.st_mode)) {
        return 0;
    }
    if (st.st_dev != s->imm_dev || st.st_ino != s->imm_ino || st.st_size != s->imm_size ||
        stat_mtime_ns(&st) != s->imm_mtime_ns || stat_ctime_ns(&st) != s->imm_ctime_ns) {
        return 0;
    }
    uint8_t cur_hdr[100];
    int fd = open(s->src_path, O_RDONLY | O_NOFOLLOW);
    if (fd < 0) return 0;
    ssize_t n = read(fd, cur_hdr, sizeof(cur_hdr));
    close(fd);
    if (n != (ssize_t)sizeof(cur_hdr)) return 0;
    return memcmp(cur_hdr, s->imm_hdr, sizeof(cur_hdr)) == 0 ? 1 : 0;
}

static int sqlite_use_immutable_directly(const char *db_path) {
    /* NEVER bypass SQLite locking when ANY real SQLite sidecar (-wal, -shm, -journal,
     * even a 0-byte -wal!) exists on disk: a live writer may hold the DB open with an
     * empty WAL and checkpoint mid-backup. Only truly standalone DBs with ZERO real
     * SQLite sidecars may use ?immutable=1 (paired with per-step stat+header guards). */
    if (has_any_real_sidecar(db_path)) {
        return 0;
    }
    if (sqlite_header_is_wal_mode(db_path)) {
        return 1;
    }
    if (has_foreign_sidecar(db_path)) {
        /* Rollback-mode DB with a foreign non-SQLite sibling file (e.g. a 28-byte
         * text file named <db>-journal) and no real sidecars: open with ?immutable=1
         * (guarded by per-step stat+header checks) so SQLite never deletes the file. */
        return 1;
    }
    return 0;
}

static int sqlite_immutable_fallback_allowed(const char *db_path) {
    return sqlite_header_is_wal_mode(db_path) && !has_any_real_sidecar(db_path);
}

/* Open a read-only SQLite snapshot backed by zero-disk sqlite3_backup VFS.
 * Writes [page_size, initial_page_count] into meta[0..1].
 * Returns opaque non-zero handle as u64, or 0 on error.
 */
uint64_t bl_sqlite_snap_open(const uint8_t *path_s, size_t path_n, uint64_t *meta, size_t meta_len) {
    char p[PATH_MAX];
    if (copy_path(p, path_s, path_n) != 0 || !meta || meta_len < 2) {
        return 0;
    }
    BlSqliteSnap *s = (BlSqliteSnap *)calloc(1, sizeof(BlSqliteSnap));
    if (!s) {
        return 0;
    }
    memcpy(s->src_path, p, strlen(p) + 1);
    int used_immutable = 0;
    if (sqlite_use_immutable_directly(p)) {
        char uri[PATH_MAX * 3 + 32];
        if (record_immutable_guard(s, p) &&
            make_immutable_uri(uri, sizeof(uri), p) == 0 &&
            sqlite3_open_v2(uri, &s->src, SQLITE_OPEN_READONLY | SQLITE_OPEN_URI, NULL) == SQLITE_OK) {
            sqlite3_busy_timeout(s->src, 5000);
            used_immutable = 1;
        } else {
            if (s->src) sqlite3_close(s->src);
            s->src = NULL;
        }
    } else if (has_foreign_sidecar(p)) {
        /* Real active WAL/journal coexists with a foreign non-SQLite sibling file:
         * refuse to open in-place so SQLite never overwrites/truncates the foreign file.
         * Capture will record an explicit UnresolvedGap. */
        free(s);
        return 0;
    }
    if (!s->src) {
        if (sqlite3_open_v2(p, &s->src, SQLITE_OPEN_READONLY, NULL) != SQLITE_OK) {
            if (s->src) sqlite3_close(s->src);
            s->src = NULL;
        } else {
            sqlite3_busy_timeout(s->src, 5000);
            sqlite3_stmt *probe = NULL;
            int probe_ok = 0;
            if (sqlite3_prepare_v2(s->src, "PRAGMA page_count;", -1, &probe, NULL) == SQLITE_OK) {
                if (sqlite3_step(probe) == SQLITE_ROW) {
                    probe_ok = 1;
                }
                sqlite3_finalize(probe);
            }
            if (!probe_ok) {
                sqlite3_close(s->src);
                s->src = NULL;
            }
        }
    }
    if (!s->src && sqlite_immutable_fallback_allowed(p)) {
        char uri[PATH_MAX * 3 + 32];
        if (record_immutable_guard(s, p) &&
            make_immutable_uri(uri, sizeof(uri), p) == 0 &&
            sqlite3_open_v2(uri, &s->src, SQLITE_OPEN_READONLY | SQLITE_OPEN_URI, NULL) == SQLITE_OK) {
            sqlite3_busy_timeout(s->src, 5000);
            used_immutable = 1;
        } else {
            if (s->src) sqlite3_close(s->src);
            s->src = NULL;
        }
    }
    if (!s->src) {
        free(s);
        return 0;
    }
    s->used_immutable = used_immutable;

    /* Pin a consistent read snapshot on live WAL-mode databases so concurrent writes
     * and checkpoints cannot tear or mutate the snapshot mid-backup. Fail closed if
     * the read transaction cannot be pinned. */
    if (!used_immutable && sqlite_header_is_wal_mode(p)) {
        if (sqlite3_exec(s->src, "BEGIN DEFERRED;", NULL, NULL, NULL) == SQLITE_OK) {
            sqlite3_stmt *pin = NULL;
            if (sqlite3_prepare_v2(s->src, "SELECT count(*) FROM sqlite_master;", -1, &pin, NULL) == SQLITE_OK) {
                if (sqlite3_step(pin) == SQLITE_ROW) {
                    s->in_read_tx = 1;
                }
                sqlite3_finalize(pin);
            }
            if (!s->in_read_tx) {
                (void)sqlite3_exec(s->src, "ROLLBACK;", NULL, NULL, NULL);
            }
        }
        if (!s->in_read_tx) {
            sqlite3_close(s->src);
            free(s);
            return 0;
        }
    }

    sqlite3_stmt *stmt = NULL;
    uint32_t page_size = 4096;
    if (sqlite3_prepare_v2(s->src, "PRAGMA page_size;", -1, &stmt, NULL) == SQLITE_OK) {
        if (sqlite3_step(stmt) == SQLITE_ROW) {
            int ps = sqlite3_column_int(stmt, 0);
            if (ps >= 512 && ps <= 65536) {
                page_size = (uint32_t)ps;
            }
        }
        sqlite3_finalize(stmt);
    }
    s->page_size = page_size;

    uint64_t page_count = 0;
    if (sqlite3_prepare_v2(s->src, "PRAGMA page_count;", -1, &stmt, NULL) == SQLITE_OK) {
        if (sqlite3_step(stmt) == SQLITE_ROW) {
            sqlite3_int64 pc = sqlite3_column_int64(stmt, 0);
            if (pc > 0) page_count = (uint64_t)pc;
        }
        sqlite3_finalize(stmt);
    }

    bl_vfs_seq++;
    snprintf(s->vfs_name, sizeof(s->vfs_name), "bl_cap_%llu_%d", (unsigned long long)bl_vfs_seq, (int)getpid());
    s->vfs.iVersion = 1;
    s->vfs.szOsFile = (int)sizeof(BlMemFile);
    s->vfs.mxPathname = 256;
    s->vfs.zName = s->vfs_name;
    s->vfs.pAppData = s;
    s->vfs.xOpen = bl_vfs_open;
    s->vfs.xDelete = bl_vfs_delete;
    s->vfs.xAccess = bl_vfs_access;
    s->vfs.xFullPathname = bl_vfs_fullpathname;
    s->vfs.xRandomness = bl_vfs_randomness;
    s->vfs.xSleep = bl_vfs_sleep;
    s->vfs.xCurrentTime = bl_vfs_current_time;

    if (sqlite3_vfs_register(&s->vfs, 0) != SQLITE_OK) {
        if (s->in_read_tx) (void)sqlite3_exec(s->src, "ROLLBACK;", NULL, NULL, NULL);
        sqlite3_close(s->src);
        free(s);
        return 0;
    }

    if (sqlite3_open_v2("snap", &s->dst, SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE, s->vfs_name) != SQLITE_OK) {
        if (s->dst) sqlite3_close(s->dst);
        sqlite3_vfs_unregister(&s->vfs);
        if (s->in_read_tx) (void)sqlite3_exec(s->src, "ROLLBACK;", NULL, NULL, NULL);
        sqlite3_close(s->src);
        free(s);
        return 0;
    }

    /* Match destination page size and force immediate pager cache spill (required on
     * Apple system SQLite 3.54+ as well as upstream SQLite) so pages stream out in
     * bounded 128-page batches with O(1) RAM even on 25+ GiB databases. */
    char ps_sql[192];
    snprintf(
        ps_sql,
        sizeof(ps_sql),
        "PRAGMA page_size = %u; PRAGMA cache_size = 16; PRAGMA cache_spill = 16; PRAGMA journal_mode = OFF; PRAGMA synchronous = OFF;",
        (unsigned)page_size
    );
    (void)sqlite3_exec(s->dst, ps_sql, NULL, NULL, NULL);

    s->backup = sqlite3_backup_init(s->dst, "main", s->src, "main");
    if (!s->backup) {
        sqlite3_close(s->dst);
        sqlite3_vfs_unregister(&s->vfs);
        if (s->in_read_tx) (void)sqlite3_exec(s->src, "ROLLBACK;", NULL, NULL, NULL);
        sqlite3_close(s->src);
        free(s);
        return 0;
    }

    meta[0] = (uint64_t)page_size;
    meta[1] = page_count;
    return (uint64_t)(uintptr_t)s;
}

/* Step at most `max_pages` pages into internal growable step buffer.
 * Writes status[0..3] = [pages_written, total_page_count, is_done (0 or 1), restarted (0 or 1)].
 * Returns 0 on success, -1 on error.
 */
int32_t bl_sqlite_snap_step(
    uint64_t handle,
    uint32_t max_pages,
    uint64_t *status, size_t status_len
) {
    BlSqliteSnap *s = (BlSqliteSnap *)(uintptr_t)handle;
    if (!s || !s->backup || !status || status_len < 4) {
        return -1;
    }
    s->written_pages = 0;
    s->oom = 0;

    int rc = SQLITE_BUSY;
    for (int retries = 0; retries < 20; retries++) {
        rc = sqlite3_backup_step(s->backup, (int)max_pages);
        if (rc == SQLITE_OK || rc == SQLITE_DONE) {
            break;
        }
        if (rc == SQLITE_BUSY || rc == SQLITE_LOCKED) {
            bl_sleep_us(10000);
            continue;
        }
        break;
    }

    if (s->oom || (rc != SQLITE_OK && rc != SQLITE_DONE)) {
        return -1;
    }
    int total = sqlite3_backup_pagecount(s->backup);
    int rem = sqlite3_backup_remaining(s->backup);
    if (!s->has_stepped) {
        s->has_stepped = 1;
        s->initial_total = total;
        s->prev_remaining = rem;
    } else {
        if (total != s->initial_total || rem > s->prev_remaining) {
            s->restarted = 1;
        }
        s->prev_remaining = rem;
    }
    if (s->used_immutable && !verify_immutable_guard(s)) {
        s->restarted = 1;
    }
    status[0] = (uint64_t)s->written_pages;
    status[1] = total > 0 ? (uint64_t)total : 0ULL;
    status[2] = (rc == SQLITE_DONE) ? 1ULL : 0ULL;
    status[3] = (uint64_t)(s->restarted ? 1ULL : 0ULL);
    return 0;
}

/* Copy captured page `idx` from the last step into out_buf[0..page_size) and
 * return its 0-based page_no (or UINT64_MAX on error).
 */
uint64_t bl_sqlite_snap_get_page(
    uint64_t handle,
    uint64_t idx,
    uint8_t *out_buf, size_t out_buf_len
) {
    BlSqliteSnap *s = (BlSqliteSnap *)(uintptr_t)handle;
    if (!s || idx >= s->written_pages || !out_buf || out_buf_len < (size_t)s->page_size) {
        return UINT64_MAX;
    }
    memcpy(out_buf, s->step_buf + (idx * (size_t)s->page_size), (size_t)s->page_size);
    return s->step_page_nos[idx];
}

void bl_sqlite_snap_close(uint64_t handle) {
    BlSqliteSnap *s = (BlSqliteSnap *)(uintptr_t)handle;
    if (!s) {
        return;
    }
    if (s->backup) {
        sqlite3_backup_finish(s->backup);
    }
    if (s->dst) {
        sqlite3_close(s->dst);
    }
    sqlite3_vfs_unregister(&s->vfs);
    if (s->src) {
        if (s->in_read_tx) {
            (void)sqlite3_exec(s->src, "ROLLBACK;", NULL, NULL, NULL);
        }
        sqlite3_close(s->src);
    }
    free(s->step_page_nos);
    free(s->step_buf);
    free(s);
}

static int make_immutable_uri(char *out, size_t out_cap, const char *path) {
    /* Escape '%', '?' and '#' per SQLite URI filename rules and append ?immutable=1. */
    size_t pos = 0;
    const char *pfx = "file:";
    size_t plen = strlen(pfx);
    if (plen + 1 >= out_cap) return -1;
    memcpy(out, pfx, plen);
    pos += plen;
    for (size_t i = 0; path[i] != '\0'; i++) {
        if (pos + 20 >= out_cap) return -1;
        if (path[i] == '%') {
            memcpy(out + pos, "%25", 3);
            pos += 3;
        } else if (path[i] == '?') {
            memcpy(out + pos, "%3f", 3);
            pos += 3;
        } else if (path[i] == '#') {
            memcpy(out + pos, "%23", 3);
            pos += 3;
        } else {
            out[pos++] = path[i];
        }
    }
    const char *sfx = "?immutable=1";
    size_t slen = strlen(sfx);
    if (pos + slen + 1 >= out_cap) return -1;
    memcpy(out + pos, sfx, slen + 1);
    return 0;
}

static int bl_dummy_collation_cmp(void *ctx, int len_a, const void *a, int len_b, const void *b) {
    (void)ctx;
    int min_len = len_a < len_b ? len_a : len_b;
    int cmp = min_len > 0 ? memcmp(a, b, (size_t)min_len) : 0;
    if (cmp != 0) return cmp;
    return len_a < len_b ? -1 : (len_a > len_b ? 1 : 0);
}

static void bl_collation_needed_cb(void *ctx, sqlite3 *db, int eTextRep, const char *zName) {
    (void)ctx;
    (void)eTextRep;
    (void)sqlite3_create_collation(db, zName, SQLITE_UTF8, NULL, bl_dummy_collation_cmp);
}

static int run_single_ok_pragma(sqlite3 *db, const char *sql, int *missing_collation_out) {
    sqlite3_stmt *stmt = NULL;
    int ok = 0;
    int rc = sqlite3_prepare_v2(db, sql, -1, &stmt, NULL);
    if (rc == SQLITE_OK) {
        int src = sqlite3_step(stmt);
        if (src == SQLITE_ROW) {
            const unsigned char *txt = sqlite3_column_text(stmt, 0);
            if (txt && strcmp((const char *)txt, "ok") == 0 && sqlite3_step(stmt) == SQLITE_DONE) {
                ok = 1;
            }
        } else if (src != SQLITE_DONE) {
            const char *msg = sqlite3_errmsg(db);
            if (missing_collation_out && msg && strstr(msg, "no such collation sequence") != NULL) {
                *missing_collation_out = 1;
            }
        }
        sqlite3_finalize(stmt);
    } else {
        const char *msg = sqlite3_errmsg(db);
        if (missing_collation_out && msg && strstr(msg, "no such collation sequence") != NULL) {
            *missing_collation_out = 1;
        }
    }
    return ok;
}

int32_t bl_sqlite_integrity_check(const uint8_t *path_s, size_t path_n) {
    char p[PATH_MAX];
    char uri[PATH_MAX * 3 + 32];
    if (copy_path(p, path_s, path_n) != 0 || make_immutable_uri(uri, sizeof(uri), p) != 0) {
        return -1;
    }
    sqlite3 *db = NULL;
    if (sqlite3_open_v2(uri, &db, SQLITE_OPEN_READONLY | SQLITE_OPEN_URI, NULL) != SQLITE_OK) {
        if (db) sqlite3_close(db);
        return -1;
    }
    int missing_coll = 0;
    int ok = run_single_ok_pragma(db, "PRAGMA integrity_check;", &missing_coll);
    if (!ok && missing_coll) {
        /* Application-defined custom collation: register a structural-parse fallback
         * and run PRAGMA quick_check so B-tree pages, overflow chains, and freelist
         * are verified without falsely failing on unknown custom index sort orders. */
        if (sqlite3_collation_needed(db, NULL, bl_collation_needed_cb) == SQLITE_OK) {
            ok = run_single_ok_pragma(db, "PRAGMA quick_check;", NULL);
        }
    }
    sqlite3_close(db);
    return ok ? 0 : -1;
}

/* Execute SQL statements against a local database (used by self-contained tests). */
int32_t bl_sqlite_exec(const uint8_t *path_s, size_t path_n, const uint8_t *sql_s, size_t sql_n) {
    char p[PATH_MAX];
    if (copy_path(p, path_s, path_n) != 0 || !sql_s || sql_n == 0) {
        return -1;
    }
    char *sql = (char *)malloc(sql_n + 1);
    if (!sql) return -1;
    memcpy(sql, sql_s, sql_n);
    sql[sql_n] = '\0';

    sqlite3 *db = NULL;
    int rc = sqlite3_open_v2(p, &db, SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE, NULL);
    if (rc == SQLITE_OK) {
        rc = sqlite3_exec(db, sql, NULL, NULL, NULL);
    }
    if (db) sqlite3_close(db);
    free(sql);
    return rc == SQLITE_OK ? 0 : -1;
}

/* Query a single integer result (e.g. SELECT count(*) FROM ...) for verification tests. */
int64_t bl_sqlite_query_i64(const uint8_t *path_s, size_t path_n, const uint8_t *sql_s, size_t sql_n) {
    char p[PATH_MAX];
    char uri[PATH_MAX * 3 + 32];
    if (copy_path(p, path_s, path_n) != 0 || make_immutable_uri(uri, sizeof(uri), p) != 0 || !sql_s || sql_n == 0) {
        return -1;
    }
    char *sql = (char *)malloc(sql_n + 1);
    if (!sql) return -1;
    memcpy(sql, sql_s, sql_n);
    sql[sql_n] = '\0';

    sqlite3 *db = NULL;
    int64_t out = -1;
    if (sqlite3_open_v2(uri, &db, SQLITE_OPEN_READONLY | SQLITE_OPEN_URI, NULL) == SQLITE_OK) {
        sqlite3_stmt *stmt = NULL;
        if (sqlite3_prepare_v2(db, sql, -1, &stmt, NULL) == SQLITE_OK) {
            if (sqlite3_step(stmt) == SQLITE_ROW) {
                out = (int64_t)sqlite3_column_int64(stmt, 0);
            }
            sqlite3_finalize(stmt);
        }
    }
    if (db) sqlite3_close(db);
    free(sql);
    return out;
}

/* ---------- 3. Atomic no-clobber publish, POSIX metadata & telemetry ---------- */

int32_t bl_publish_noclobber(
    const uint8_t *tmp_s, size_t tmp_n,
    const uint8_t *dst_s, size_t dst_n
) {
    char tmp[PATH_MAX];
    char dst[PATH_MAX];
    if (copy_path(tmp, tmp_s, tmp_n) != 0 || copy_path(dst, dst_s, dst_n) != 0) {
        return -1;
    }
    if (link(tmp, dst) == 0) {
        (void)unlink(tmp);
        return 0;
    }
    if (errno == EEXIST) {
        (void)unlink(tmp);
        return 1;
    }
    return -1;
}

int32_t bl_create_symlink(
    const uint8_t *target_s, size_t target_n,
    const uint8_t *link_s, size_t link_n
) {
    char target[PATH_MAX];
    char link_p[PATH_MAX];
    if (copy_path(target, target_s, target_n) != 0 || copy_path(link_p, link_s, link_n) != 0) {
        return -1;
    }
    (void)unlink(link_p);
    return symlink(target, link_p) == 0 ? 0 : -1;
}

int32_t bl_chmod_path(const uint8_t *path_s, size_t path_n, uint32_t mode) {
    char p[PATH_MAX];
    if (copy_path(p, path_s, path_n) != 0) {
        return -1;
    }
    return chmod(p, (mode_t)(mode & 07777u)) == 0 ? 0 : -1;
}

int64_t bl_statvfs_avail(const uint8_t *path_s, size_t path_n) {
    char p[PATH_MAX];
    struct statvfs v;
    if (copy_path(p, path_s, path_n) != 0 || statvfs(p, &v) != 0) {
        return -1;
    }
    uint64_t avail = (uint64_t)v.f_bavail * (uint64_t)v.f_frsize;
    if (avail > (uint64_t)INT64_MAX) {
        return INT64_MAX;
    }
    return (int64_t)avail;
}

int32_t bl_proc_telemetry(uint64_t *out, size_t out_len) {
    if (!out || out_len < 4) {
        return -1;
    }
    struct rusage ru;
    if (getrusage(RUSAGE_SELF, &ru) != 0) {
        return -1;
    }
#ifdef __APPLE__
    uint64_t peak_rss = (uint64_t)ru.ru_maxrss;
    uint64_t cur_rss = peak_rss;
    struct mach_task_basic_info info;
    mach_msg_type_number_t count = MACH_TASK_BASIC_INFO_COUNT;
    if (task_info(mach_task_self(), MACH_TASK_BASIC_INFO, (task_info_t)&info, &count) == KERN_SUCCESS) {
        cur_rss = (uint64_t)info.resident_size;
    }
#else
    uint64_t peak_rss = (uint64_t)ru.ru_maxrss * 1024ULL;
    uint64_t cur_rss = peak_rss;
    FILE *fp = fopen("/proc/self/statm", "r");
    if (fp) {
        unsigned long long size_pages = 0, resident_pages = 0;
        if (fscanf(fp, "%llu %llu", &size_pages, &resident_pages) == 2) {
            long page_sz = sysconf(_SC_PAGESIZE);
            if (page_sz > 0) {
                cur_rss = (uint64_t)resident_pages * (uint64_t)page_sz;
            }
        }
        fclose(fp);
    }
#endif
    uint64_t user_us = (uint64_t)ru.ru_utime.tv_sec * 1000000ULL + (uint64_t)ru.ru_utime.tv_usec;
    uint64_t sys_us = (uint64_t)ru.ru_stime.tv_sec * 1000000ULL + (uint64_t)ru.ru_stime.tv_usec;
    out[0] = peak_rss;
    out[1] = cur_rss;
    out[2] = user_us;
    out[3] = sys_us;
    return 0;
}

/* ---------- 4. On-disk rebuildable SQLite chunk index (bounded RAM) ---------- */

typedef struct BlChunkIdx {
    sqlite3 *db;
    sqlite3_stmt *stmt_get;
    sqlite3_stmt *stmt_put;
    sqlite3_stmt *stmt_pack_get;
    sqlite3_stmt *stmt_pack_ins;
    sqlite3_stmt *stmt_pack_touch;
} BlChunkIdx;

static int hex_nibble(uint8_t c) {
    if (c >= '0' && c <= '9') return (int)(c - '0');
    if (c >= 'a' && c <= 'f') return (int)(c - 'a' + 10);
    if (c >= 'A' && c <= 'F') return (int)(c - 'A' + 10);
    return -1;
}

static int hex64_to_bin32(const uint8_t *hex, size_t n, uint8_t out[32]) {
    if (!hex || n != 64) return -1;
    for (size_t i = 0; i < 32; i++) {
        int hi = hex_nibble(hex[i * 2]);
        int lo = hex_nibble(hex[i * 2 + 1]);
        if (hi < 0 || lo < 0) return -1;
        out[i] = (uint8_t)((hi << 4) | lo);
    }
    return 0;
}

static void bin32_to_hex64(const uint8_t in[32], uint8_t out[64]) {
    static const char kHex[16] = "0123456789abcdef";
    for (size_t i = 0; i < 32; i++) {
        out[i * 2] = (uint8_t)kHex[(in[i] >> 4) & 0x0f];
        out[i * 2 + 1] = (uint8_t)kHex[in[i] & 0x0f];
    }
}

static int hex16_to_u64(const uint8_t *hex, size_t n, uint64_t *out) {
    if (!hex || n < 16 || !out) return -1;
    uint64_t v = 0;
    for (size_t i = 0; i < 16; i++) {
        int nib = hex_nibble(hex[i]);
        if (nib < 0) return -1;
        v = (v << 4) | (uint64_t)nib;
    }
    *out = v;
    return 0;
}

static void u64_to_hex16(uint64_t v, uint8_t out[16]) {
    static const char kHex[16] = "0123456789abcdef";
    for (int i = 15; i >= 0; i--) {
        out[i] = (uint8_t)kHex[v & 0x0f];
        v >>= 4;
    }
}

static int64_t chunk_idx_intern_pack(BlChunkIdx *idx, const uint8_t pid_bin[32]) {
    sqlite3_reset(idx->stmt_pack_get);
    sqlite3_clear_bindings(idx->stmt_pack_get);
    sqlite3_bind_blob(idx->stmt_pack_get, 1, pid_bin, 32, SQLITE_STATIC);
    int rc = sqlite3_step(idx->stmt_pack_get);
    if (rc == SQLITE_ROW) {
        int64_t id = (int64_t)sqlite3_column_int64(idx->stmt_pack_get, 0);
        sqlite3_reset(idx->stmt_pack_get);
        return id;
    }
    sqlite3_reset(idx->stmt_pack_get);
    if (rc != SQLITE_DONE) return -1;

    sqlite3_reset(idx->stmt_pack_ins);
    sqlite3_clear_bindings(idx->stmt_pack_ins);
    sqlite3_bind_blob(idx->stmt_pack_ins, 1, pid_bin, 32, SQLITE_STATIC);
    rc = sqlite3_step(idx->stmt_pack_ins);
    sqlite3_reset(idx->stmt_pack_ins);
    if (rc != SQLITE_DONE) return -1;

    sqlite3_reset(idx->stmt_pack_get);
    sqlite3_clear_bindings(idx->stmt_pack_get);
    sqlite3_bind_blob(idx->stmt_pack_get, 1, pid_bin, 32, SQLITE_STATIC);
    rc = sqlite3_step(idx->stmt_pack_get);
    int64_t id = (rc == SQLITE_ROW) ? (int64_t)sqlite3_column_int64(idx->stmt_pack_get, 0) : -1;
    sqlite3_reset(idx->stmt_pack_get);
    return id;
}

uint64_t bl_chunk_idx_open(const uint8_t *path_s, size_t path_n) {
    char p[PATH_MAX];
    if (copy_path(p, path_s, path_n) != 0) {
        return 0;
    }
    BlChunkIdx *idx = (BlChunkIdx *)calloc(1, sizeof(BlChunkIdx));
    if (!idx) return 0;

    if (sqlite3_open_v2(p, &idx->db, SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE, NULL) != SQLITE_OK) {
        if (idx->db) sqlite3_close(idx->db);
        free(idx);
        return 0;
    }
    sqlite3_busy_timeout(idx->db, 5000);

    /* Migrate legacy `chunks` tables (v1 without `row_mac`, or v2 with wide 32B
     * `pack_id` + 32B `row_mac` per row) to compact v3 (`pack_ref` interned in
     * `chunk_packs` + 64-bit keyed BLAKE3 `row_mac` + incremental auto_vacuum).
     * For v2 (which already has 32B `row_mac`), migrate all verified rows losslessly
     * in-place so existing spools keep 100% of their dedup cache across upgrades. */
    {
        sqlite3_stmt *ti = NULL;
        int has_table = 0;
        int has_pack_ref = 0;
        int has_row_mac = 0;
        if (sqlite3_prepare_v2(idx->db, "PRAGMA table_info('chunks');", -1, &ti, NULL) == SQLITE_OK) {
            while (sqlite3_step(ti) == SQLITE_ROW) {
                has_table = 1;
                const unsigned char *cn = sqlite3_column_text(ti, 1);
                if (cn && strcmp((const char *)cn, "pack_ref") == 0) {
                    has_pack_ref = 1;
                } else if (cn && strcmp((const char *)cn, "row_mac") == 0) {
                    has_row_mac = 1;
                }
            }
            sqlite3_finalize(ti);
        }
        if (has_table && !has_pack_ref && has_row_mac) {
            /* Atomic sibling-file v2 -> v3 migration: never mutate the live v2
             * database with journal_mode = OFF. If disk fills or the process is
             * killed mid-migration, remove the temp file and leave the original
             * v2 chunks.sqlite completely intact. */
            char tmp_p[PATH_MAX];
            int tn = snprintf(tmp_p, sizeof(tmp_p), "%s.v3.tmp.%ld", p, (long)getpid());
            if (tn <= 0 || (size_t)tn >= sizeof(tmp_p)) {
                sqlite3_close(idx->db);
                free(idx);
                return 0;
            }
            (void)unlink(tmp_p);
            sqlite3 *dst_db = NULL;
            int mig_ok = 0;
            if (sqlite3_open_v2(tmp_p, &dst_db, SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE, NULL) == SQLITE_OK) {
                (void)sqlite3_exec(
                    dst_db,
                    "PRAGMA auto_vacuum = INCREMENTAL;"
                    "PRAGMA journal_mode = OFF;"
                    "PRAGMA synchronous = OFF;"
                    "PRAGMA temp_store = MEMORY;"
                    "PRAGMA cache_size = -65536;",
                    NULL, NULL, NULL
                );
                if (sqlite3_exec(
                        dst_db,
                        "BEGIN IMMEDIATE;"
                        "CREATE TABLE chunk_packs ("
                        "  id INTEGER PRIMARY KEY AUTOINCREMENT,"
                        "  pack_id BLOB NOT NULL UNIQUE,"
                        "  last_seq INTEGER NOT NULL DEFAULT 0"
                        ");"
                        "CREATE TABLE chunks ("
                        "  chunk_id BLOB PRIMARY KEY,"
                        "  pack_ref INTEGER NOT NULL,"
                        "  pack_offset INTEGER NOT NULL,"
                        "  raw_length INTEGER NOT NULL,"
                        "  row_mac INTEGER NOT NULL"
                        ") WITHOUT ROWID;",
                        NULL, NULL, NULL
                    ) == SQLITE_OK) {
                    sqlite3_stmt *sel = NULL;
                    sqlite3_stmt *ins_pack = NULL;
                    sqlite3_stmt *sel_pack = NULL;
                    sqlite3_stmt *ins_chunk = NULL;
                    if (sqlite3_prepare_v2(
                            idx->db,
                            "SELECT chunk_id, pack_id, pack_offset, raw_length, row_mac "
                            "FROM chunks "
                            "WHERE length(chunk_id) = 32 AND length(pack_id) = 32 AND length(row_mac) = 32;",
                            -1, &sel, NULL
                        ) == SQLITE_OK &&
                        sqlite3_prepare_v2(
                            dst_db,
                            "INSERT OR IGNORE INTO chunk_packs(pack_id, last_seq) VALUES (?1, 0);",
                            -1, &ins_pack, NULL
                        ) == SQLITE_OK &&
                        sqlite3_prepare_v2(
                            dst_db,
                            "SELECT id FROM chunk_packs WHERE pack_id = ?1;",
                            -1, &sel_pack, NULL
                        ) == SQLITE_OK &&
                        sqlite3_prepare_v2(
                            dst_db,
                            "INSERT OR REPLACE INTO chunks(chunk_id, pack_ref, pack_offset, raw_length, row_mac) "
                            "VALUES (?1, ?2, ?3, ?4, ?5);",
                            -1, &ins_chunk, NULL
                        ) == SQLITE_OK) {
                        int step_rc = SQLITE_OK;
                        mig_ok = 1;
                        while ((step_rc = sqlite3_step(sel)) == SQLITE_ROW) {
                            const uint8_t *cid_b = (const uint8_t *)sqlite3_column_blob(sel, 0);
                            int cid_len = sqlite3_column_bytes(sel, 0);
                            const uint8_t *pid_b = (const uint8_t *)sqlite3_column_blob(sel, 1);
                            int pid_len = sqlite3_column_bytes(sel, 1);
                            sqlite3_int64 poff = sqlite3_column_int64(sel, 2);
                            sqlite3_int64 rlen = sqlite3_column_int64(sel, 3);
                            const uint8_t *mac_b = (const uint8_t *)sqlite3_column_blob(sel, 4);
                            int mac_len = sqlite3_column_bytes(sel, 4);
                            if (!cid_b || cid_len != 32 || !pid_b || pid_len != 32 || !mac_b || mac_len != 32) {
                                continue;
                            }
                            sqlite3_reset(ins_pack);
                            sqlite3_bind_blob(ins_pack, 1, pid_b, 32, SQLITE_STATIC);
                            if (sqlite3_step(ins_pack) != SQLITE_DONE) {
                                mig_ok = 0;
                                break;
                            }
                            sqlite3_reset(sel_pack);
                            sqlite3_bind_blob(sel_pack, 1, pid_b, 32, SQLITE_STATIC);
                            if (sqlite3_step(sel_pack) != SQLITE_ROW) {
                                mig_ok = 0;
                                break;
                            }
                            sqlite3_int64 pref = sqlite3_column_int64(sel_pack, 0);
                            uint64_t mac_u64 =
                                ((uint64_t)mac_b[0] << 56) | ((uint64_t)mac_b[1] << 48) |
                                ((uint64_t)mac_b[2] << 40) | ((uint64_t)mac_b[3] << 32) |
                                ((uint64_t)mac_b[4] << 24) | ((uint64_t)mac_b[5] << 16) |
                                ((uint64_t)mac_b[6] << 8)  | (uint64_t)mac_b[7];
                            sqlite3_reset(ins_chunk);
                            sqlite3_bind_blob(ins_chunk, 1, cid_b, 32, SQLITE_STATIC);
                            sqlite3_bind_int64(ins_chunk, 2, pref);
                            sqlite3_bind_int64(ins_chunk, 3, poff);
                            sqlite3_bind_int64(ins_chunk, 4, rlen);
                            sqlite3_bind_int64(ins_chunk, 5, (sqlite3_int64)mac_u64);
                            if (sqlite3_step(ins_chunk) != SQLITE_DONE) {
                                mig_ok = 0;
                                break;
                            }
                        }
                        if (step_rc != SQLITE_DONE) {
                            mig_ok = 0;
                        }
                    }
                    if (sel) sqlite3_finalize(sel);
                    if (ins_pack) sqlite3_finalize(ins_pack);
                    if (sel_pack) sqlite3_finalize(sel_pack);
                    if (ins_chunk) sqlite3_finalize(ins_chunk);
                    if (mig_ok && sqlite3_exec(dst_db, "COMMIT;", NULL, NULL, NULL) != SQLITE_OK) {
                        mig_ok = 0;
                    }
                }
                if (sqlite3_close(dst_db) != SQLITE_OK) {
                    mig_ok = 0;
                }
                dst_db = NULL;
            }
            if (mig_ok) {
                (void)chmod(tmp_p, 0600);
                int tfd = open(tmp_p, O_RDONLY);
                if (tfd >= 0) {
                    if (fsync(tfd) != 0) mig_ok = 0;
                    close(tfd);
                } else {
                    mig_ok = 0;
                }
            }
            if (mig_ok) {
                sqlite3_close(idx->db);
                idx->db = NULL;
                char wal_p[PATH_MAX], shm_p[PATH_MAX];
                if (snprintf(wal_p, sizeof(wal_p), "%s-wal", p) < (int)sizeof(wal_p)) (void)unlink(wal_p);
                if (snprintf(shm_p, sizeof(shm_p), "%s-shm", p) < (int)sizeof(shm_p)) (void)unlink(shm_p);
                if (rename(tmp_p, p) != 0 ||
                    sqlite3_open_v2(p, &idx->db, SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE, NULL) != SQLITE_OK) {
                    (void)unlink(tmp_p);
                    if (idx->db) sqlite3_close(idx->db);
                    free(idx);
                    return 0;
                }
                sqlite3_busy_timeout(idx->db, 5000);
            } else {
                (void)unlink(tmp_p);
                sqlite3_close(idx->db);
                free(idx);
                return 0;
            }
        } else if (has_table && !has_pack_ref) {
            (void)sqlite3_exec(idx->db, "DROP TABLE IF EXISTS chunks; DROP TABLE IF EXISTS chunk_packs; PRAGMA auto_vacuum = INCREMENTAL; VACUUM;", NULL, NULL, NULL);
        } else if (!has_table) {
            (void)sqlite3_exec(idx->db, "PRAGMA auto_vacuum = INCREMENTAL;", NULL, NULL, NULL);
        }
    }

    const char *init_sql =
        "PRAGMA journal_mode = WAL;"
        "PRAGMA synchronous = OFF;"
        "PRAGMA wal_autocheckpoint = 16384;"
        "PRAGMA cache_size = -65536;"
        "PRAGMA temp_store = MEMORY;";
    if (sqlite3_exec(idx->db, init_sql, NULL, NULL, NULL) != SQLITE_OK) {
        sqlite3_close(idx->db);
        free(idx);
        return 0;
    }

    const char *schema_sql =
        "CREATE TABLE IF NOT EXISTS chunk_packs ("
        "  id INTEGER PRIMARY KEY AUTOINCREMENT,"
        "  pack_id BLOB NOT NULL UNIQUE,"
        "  last_seq INTEGER NOT NULL DEFAULT 0"
        ");"
        "CREATE TABLE IF NOT EXISTS chunks ("
        "  chunk_id BLOB PRIMARY KEY,"
        "  pack_ref INTEGER NOT NULL,"
        "  pack_offset INTEGER NOT NULL,"
        "  raw_length INTEGER NOT NULL,"
        "  row_mac INTEGER NOT NULL"
        ") WITHOUT ROWID;";
    if (sqlite3_exec(idx->db, schema_sql, NULL, NULL, NULL) != SQLITE_OK) {
        sqlite3_close(idx->db);
        free(idx);
        return 0;
    }
    if (sqlite3_prepare_v2(
            idx->db,
            "SELECT p.pack_id, c.pack_offset, c.raw_length, c.row_mac "
            "FROM chunks c JOIN chunk_packs p ON p.id = c.pack_ref "
            "WHERE c.chunk_id = ?1;",
            -1,
            &idx->stmt_get,
            NULL
        ) != SQLITE_OK ||
        sqlite3_prepare_v2(
            idx->db,
            "INSERT OR REPLACE INTO chunks(chunk_id, pack_ref, pack_offset, raw_length, row_mac) VALUES (?1, ?2, ?3, ?4, ?5);",
            -1,
            &idx->stmt_put,
            NULL
        ) != SQLITE_OK ||
        sqlite3_prepare_v2(
            idx->db,
            "SELECT id FROM chunk_packs WHERE pack_id = ?1;",
            -1,
            &idx->stmt_pack_get,
            NULL
        ) != SQLITE_OK ||
        sqlite3_prepare_v2(
            idx->db,
            "INSERT OR IGNORE INTO chunk_packs(pack_id, last_seq) VALUES (?1, 0);",
            -1,
            &idx->stmt_pack_ins,
            NULL
        ) != SQLITE_OK ||
        sqlite3_prepare_v2(
            idx->db,
            "UPDATE chunk_packs SET last_seq = MAX(last_seq, ?2) WHERE pack_id = ?1;",
            -1,
            &idx->stmt_pack_touch,
            NULL
        ) != SQLITE_OK) {
        if (idx->stmt_get) sqlite3_finalize(idx->stmt_get);
        if (idx->stmt_put) sqlite3_finalize(idx->stmt_put);
        if (idx->stmt_pack_get) sqlite3_finalize(idx->stmt_pack_get);
        if (idx->stmt_pack_ins) sqlite3_finalize(idx->stmt_pack_ins);
        if (idx->stmt_pack_touch) sqlite3_finalize(idx->stmt_pack_touch);
        sqlite3_close(idx->db);
        free(idx);
        return 0;
    }
    return (uint64_t)(uintptr_t)idx;
}

int32_t bl_chunk_idx_get(
    uint64_t handle,
    const uint8_t *cid_s, size_t cid_n,
    uint8_t *out_pid, size_t out_pid_n,
    uint64_t *out_meta, size_t out_meta_n,
    uint8_t *out_mac, size_t out_mac_n
) {
    BlChunkIdx *idx = (BlChunkIdx *)(uintptr_t)handle;
    uint8_t cid_bin[32];
    if (!idx || !idx->stmt_get || !out_pid || out_pid_n < 64 || !out_meta || out_meta_n < 2 || !out_mac || out_mac_n < 16) {
        return -1;
    }
    if (hex64_to_bin32(cid_s, cid_n, cid_bin) != 0) {
        return 0;
    }
    sqlite3_reset(idx->stmt_get);
    sqlite3_clear_bindings(idx->stmt_get);
    sqlite3_bind_blob(idx->stmt_get, 1, cid_bin, 32, SQLITE_STATIC);
    int rc = sqlite3_step(idx->stmt_get);
    if (rc == SQLITE_ROW) {
        const void *pid_blob = sqlite3_column_blob(idx->stmt_get, 0);
        int pid_bytes = sqlite3_column_bytes(idx->stmt_get, 0);
        if (!pid_blob || pid_bytes != 32 || sqlite3_column_type(idx->stmt_get, 3) != SQLITE_INTEGER) {
            sqlite3_reset(idx->stmt_get);
            return -2;
        }
        bin32_to_hex64((const uint8_t *)pid_blob, out_pid);
        out_meta[0] = (uint64_t)sqlite3_column_int64(idx->stmt_get, 1);
        out_meta[1] = (uint64_t)sqlite3_column_int64(idx->stmt_get, 2);
        uint64_t mac_u64 = (uint64_t)sqlite3_column_int64(idx->stmt_get, 3);
        u64_to_hex16(mac_u64, out_mac);
        sqlite3_reset(idx->stmt_get);
        return 1;
    }
    sqlite3_reset(idx->stmt_get);
    return rc == SQLITE_DONE ? 0 : -1;
}

int32_t bl_chunk_idx_begin(uint64_t handle) {
    BlChunkIdx *idx = (BlChunkIdx *)(uintptr_t)handle;
    if (!idx || !idx->db) return -1;
    return sqlite3_exec(idx->db, "BEGIN IMMEDIATE;", NULL, NULL, NULL) == SQLITE_OK ? 0 : -1;
}

int32_t bl_chunk_idx_put(
    uint64_t handle,
    const uint8_t *cid_s, size_t cid_n,
    const uint8_t *pid_s, size_t pid_n,
    uint64_t offset,
    uint64_t length,
    const uint8_t *mac_s, size_t mac_n
) {
    BlChunkIdx *idx = (BlChunkIdx *)(uintptr_t)handle;
    uint8_t cid_bin[32];
    uint8_t pid_bin[32];
    uint64_t mac_u64 = 0;
    if (!idx || !idx->stmt_put) return -1;
    if (hex64_to_bin32(cid_s, cid_n, cid_bin) != 0
        || hex64_to_bin32(pid_s, pid_n, pid_bin) != 0
        || hex16_to_u64(mac_s, mac_n, &mac_u64) != 0) {
        return -1;
    }
    int64_t pack_ref = chunk_idx_intern_pack(idx, pid_bin);
    if (pack_ref <= 0) return -1;

    sqlite3_reset(idx->stmt_put);
    sqlite3_clear_bindings(idx->stmt_put);
    sqlite3_bind_blob(idx->stmt_put, 1, cid_bin, 32, SQLITE_STATIC);
    sqlite3_bind_int64(idx->stmt_put, 2, (sqlite3_int64)pack_ref);
    sqlite3_bind_int64(idx->stmt_put, 3, (sqlite3_int64)offset);
    sqlite3_bind_int64(idx->stmt_put, 4, (sqlite3_int64)length);
    sqlite3_bind_int64(idx->stmt_put, 5, (sqlite3_int64)mac_u64);
    int rc = sqlite3_step(idx->stmt_put);
    sqlite3_reset(idx->stmt_put);
    return rc == SQLITE_DONE ? 0 : -1;
}

int32_t bl_chunk_idx_touch_pack(uint64_t handle, const uint8_t *pid_s, size_t pid_n, uint64_t seq) {
    BlChunkIdx *idx = (BlChunkIdx *)(uintptr_t)handle;
    uint8_t pid_bin[32];
    if (!idx || !idx->stmt_pack_touch || hex64_to_bin32(pid_s, pid_n, pid_bin) != 0) {
        return -1;
    }
    sqlite3_reset(idx->stmt_pack_touch);
    sqlite3_clear_bindings(idx->stmt_pack_touch);
    sqlite3_bind_blob(idx->stmt_pack_touch, 1, pid_bin, 32, SQLITE_STATIC);
    sqlite3_bind_int64(idx->stmt_pack_touch, 2, (sqlite3_int64)seq);
    int rc = sqlite3_step(idx->stmt_pack_touch);
    sqlite3_reset(idx->stmt_pack_touch);
    return rc == SQLITE_DONE ? 0 : -1;
}

int64_t bl_chunk_idx_prune_packs_below(uint64_t handle, uint64_t min_seq) {
    BlChunkIdx *idx = (BlChunkIdx *)(uintptr_t)handle;
    if (!idx || !idx->db) return -1;
    sqlite3_stmt *chk = NULL;
    int64_t stale_packs = 0;
    if (sqlite3_prepare_v2(idx->db, "SELECT count(*) FROM chunk_packs WHERE last_seq < ?1;", -1, &chk, NULL) != SQLITE_OK) {
        return -1;
    }
    sqlite3_bind_int64(chk, 1, (sqlite3_int64)min_seq);
    if (sqlite3_step(chk) == SQLITE_ROW) {
        stale_packs = (int64_t)sqlite3_column_int64(chk, 0);
    }
    sqlite3_finalize(chk);
    if (stale_packs <= 0) return 0;

    if (sqlite3_exec(idx->db, "BEGIN IMMEDIATE;", NULL, NULL, NULL) != SQLITE_OK) return -1;
    sqlite3_stmt *del_c = NULL;
    sqlite3_stmt *del_p = NULL;
    int64_t removed = 0;
    if (sqlite3_prepare_v2(
            idx->db,
            "DELETE FROM chunks WHERE pack_ref IN (SELECT id FROM chunk_packs WHERE last_seq < ?1);",
            -1,
            &del_c,
            NULL
        ) != SQLITE_OK) {
        (void)sqlite3_exec(idx->db, "ROLLBACK;", NULL, NULL, NULL);
        return -1;
    }
    sqlite3_bind_int64(del_c, 1, (sqlite3_int64)min_seq);
    int rc = sqlite3_step(del_c);
    removed = (int64_t)sqlite3_changes(idx->db);
    sqlite3_finalize(del_c);
    if (rc != SQLITE_DONE) {
        (void)sqlite3_exec(idx->db, "ROLLBACK;", NULL, NULL, NULL);
        return -1;
    }
    if (sqlite3_prepare_v2(idx->db, "DELETE FROM chunk_packs WHERE last_seq < ?1;", -1, &del_p, NULL) != SQLITE_OK) {
        (void)sqlite3_exec(idx->db, "ROLLBACK;", NULL, NULL, NULL);
        return -1;
    }
    sqlite3_bind_int64(del_p, 1, (sqlite3_int64)min_seq);
    rc = sqlite3_step(del_p);
    sqlite3_finalize(del_p);
    if (rc != SQLITE_DONE) {
        (void)sqlite3_exec(idx->db, "ROLLBACK;", NULL, NULL, NULL);
        return -1;
    }
    if (sqlite3_exec(idx->db, "COMMIT;", NULL, NULL, NULL) != SQLITE_OK) {
        (void)sqlite3_exec(idx->db, "ROLLBACK;", NULL, NULL, NULL);
        return -1;
    }
    (void)sqlite3_exec(idx->db, "PRAGMA incremental_vacuum; PRAGMA wal_checkpoint(TRUNCATE);", NULL, NULL, NULL);
    return removed;
}

int64_t bl_chunk_idx_count(uint64_t handle);

int64_t bl_chunk_idx_cap_rows(uint64_t handle, uint64_t max_rows) {
    BlChunkIdx *idx = (BlChunkIdx *)(uintptr_t)handle;
    if (!idx || !idx->db || max_rows == 0) return 0;
    int64_t cur = bl_chunk_idx_count(handle);
    if (cur <= (int64_t)max_rows) return 0;

    sqlite3_stmt *pc = NULL;
    int64_t total_packs = 0;
    if (sqlite3_prepare_v2(idx->db, "SELECT count(*) FROM chunk_packs;", -1, &pc, NULL) == SQLITE_OK) {
        if (sqlite3_step(pc) == SQLITE_ROW) {
            total_packs = (int64_t)sqlite3_column_int64(pc, 0);
        }
        sqlite3_finalize(pc);
    }
    if (total_packs <= 1) return 0;
    int64_t drop_packs = total_packs / 5;
    if (drop_packs < 1) drop_packs = 1;

    if (sqlite3_exec(idx->db, "BEGIN IMMEDIATE;", NULL, NULL, NULL) != SQLITE_OK) return -1;
    sqlite3_stmt *del_c = NULL;
    sqlite3_stmt *del_p = NULL;
    if (sqlite3_prepare_v2(
            idx->db,
            "DELETE FROM chunks WHERE pack_ref IN (SELECT id FROM chunk_packs ORDER BY last_seq ASC, id ASC LIMIT ?1);",
            -1,
            &del_c,
            NULL
        ) != SQLITE_OK) {
        (void)sqlite3_exec(idx->db, "ROLLBACK;", NULL, NULL, NULL);
        return -1;
    }
    sqlite3_bind_int64(del_c, 1, (sqlite3_int64)drop_packs);
    int rc = sqlite3_step(del_c);
    int64_t removed = (int64_t)sqlite3_changes(idx->db);
    sqlite3_finalize(del_c);
    if (rc != SQLITE_DONE) {
        (void)sqlite3_exec(idx->db, "ROLLBACK;", NULL, NULL, NULL);
        return -1;
    }
    if (sqlite3_prepare_v2(
            idx->db,
            "DELETE FROM chunk_packs WHERE id IN (SELECT id FROM chunk_packs ORDER BY last_seq ASC, id ASC LIMIT ?1);",
            -1,
            &del_p,
            NULL
        ) != SQLITE_OK) {
        (void)sqlite3_exec(idx->db, "ROLLBACK;", NULL, NULL, NULL);
        return -1;
    }
    sqlite3_bind_int64(del_p, 1, (sqlite3_int64)drop_packs);
    rc = sqlite3_step(del_p);
    sqlite3_finalize(del_p);
    if (rc != SQLITE_DONE) {
        (void)sqlite3_exec(idx->db, "ROLLBACK;", NULL, NULL, NULL);
        return -1;
    }
    if (sqlite3_exec(idx->db, "COMMIT;", NULL, NULL, NULL) != SQLITE_OK) {
        (void)sqlite3_exec(idx->db, "ROLLBACK;", NULL, NULL, NULL);
        return -1;
    }
    (void)sqlite3_exec(idx->db, "PRAGMA incremental_vacuum; PRAGMA wal_checkpoint(TRUNCATE);", NULL, NULL, NULL);
    return removed;
}

int32_t bl_chunk_idx_delete_chunk(uint64_t handle, const uint8_t *cid_s, size_t cid_n) {
    BlChunkIdx *idx = (BlChunkIdx *)(uintptr_t)handle;
    uint8_t cid_bin[32];
    if (!idx || !idx->db || hex64_to_bin32(cid_s, cid_n, cid_bin) != 0) {
        return -1;
    }
    sqlite3_stmt *stmt = NULL;
    if (sqlite3_prepare_v2(idx->db, "DELETE FROM chunks WHERE chunk_id = ?1;", -1, &stmt, NULL) != SQLITE_OK) {
        return -1;
    }
    sqlite3_bind_blob(stmt, 1, cid_bin, 32, SQLITE_STATIC);
    int rc = sqlite3_step(stmt);
    sqlite3_finalize(stmt);
    return rc == SQLITE_DONE ? 0 : -1;
}

int32_t bl_chunk_idx_commit(uint64_t handle) {
    BlChunkIdx *idx = (BlChunkIdx *)(uintptr_t)handle;
    if (!idx || !idx->db) return -1;
    return sqlite3_exec(idx->db, "COMMIT;", NULL, NULL, NULL) == SQLITE_OK ? 0 : -1;
}

int64_t bl_chunk_idx_count(uint64_t handle) {
    BlChunkIdx *idx = (BlChunkIdx *)(uintptr_t)handle;
    if (!idx || !idx->db) return -1;
    sqlite3_stmt *stmt = NULL;
    int64_t cnt = -1;
    if (sqlite3_prepare_v2(idx->db, "SELECT count(*) FROM chunks;", -1, &stmt, NULL) == SQLITE_OK) {
        if (sqlite3_step(stmt) == SQLITE_ROW) {
            cnt = (int64_t)sqlite3_column_int64(stmt, 0);
        }
        sqlite3_finalize(stmt);
    }
    return cnt;
}

int32_t bl_chunk_idx_delete_pack(uint64_t handle, const uint8_t *pid_s, size_t pid_n) {
    BlChunkIdx *idx = (BlChunkIdx *)(uintptr_t)handle;
    uint8_t pid_bin[32];
    if (!idx || !idx->db || hex64_to_bin32(pid_s, pid_n, pid_bin) != 0) {
        return -1;
    }
    sqlite3_reset(idx->stmt_pack_get);
    sqlite3_clear_bindings(idx->stmt_pack_get);
    sqlite3_bind_blob(idx->stmt_pack_get, 1, pid_bin, 32, SQLITE_STATIC);
    int rc = sqlite3_step(idx->stmt_pack_get);
    if (rc != SQLITE_ROW) {
        sqlite3_reset(idx->stmt_pack_get);
        return rc == SQLITE_DONE ? 0 : -1;
    }
    int64_t pack_ref = (int64_t)sqlite3_column_int64(idx->stmt_pack_get, 0);
    sqlite3_reset(idx->stmt_pack_get);

    sqlite3_stmt *stmt = NULL;
    if (sqlite3_prepare_v2(idx->db, "DELETE FROM chunks WHERE pack_ref = ?1;", -1, &stmt, NULL) != SQLITE_OK) {
        return -1;
    }
    sqlite3_bind_int64(stmt, 1, (sqlite3_int64)pack_ref);
    rc = sqlite3_step(stmt);
    int changed = sqlite3_changes(idx->db);
    sqlite3_finalize(stmt);
    if (rc != SQLITE_DONE) {
        return -1;
    }
    sqlite3_stmt *dp = NULL;
    if (sqlite3_prepare_v2(idx->db, "DELETE FROM chunk_packs WHERE id = ?1;", -1, &dp, NULL) == SQLITE_OK) {
        sqlite3_bind_int64(dp, 1, (sqlite3_int64)pack_ref);
        (void)sqlite3_step(dp);
        sqlite3_finalize(dp);
    }
    if (changed > 0) {
        (void)sqlite3_exec(idx->db, "PRAGMA incremental_vacuum; PRAGMA wal_checkpoint(TRUNCATE);", NULL, NULL, NULL);
    }
    return 0;
}

/* Returns a BlMemStr handle of newline-separated hex pack_ids currently in `chunk_packs`. */
uint64_t bl_chunk_idx_list_packs_open(uint64_t handle, uint64_t *out_len, size_t out_len_cap) {
    BlChunkIdx *idx = (BlChunkIdx *)(uintptr_t)handle;
    if (!idx || !idx->db || !out_len || out_len_cap < 1) return 0;
    out_len[0] = 0;
    sqlite3_stmt *stmt = NULL;
    if (sqlite3_prepare_v2(idx->db, "SELECT pack_id FROM chunk_packs;", -1, &stmt, NULL) != SQLITE_OK) {
        return 0;
    }
    BlZstdStreamBuf *sb = (BlZstdStreamBuf *)calloc(1, sizeof(BlZstdStreamBuf));
    if (!sb) {
        sqlite3_finalize(stmt);
        return 0;
    }
    size_t cap = 4096;
    uint8_t *buf = (uint8_t *)malloc(cap);
    if (!buf) {
        free(sb);
        sqlite3_finalize(stmt);
        return 0;
    }
    size_t used = 0;
    while (sqlite3_step(stmt) == SQLITE_ROW) {
        const uint8_t *blob = (const uint8_t *)sqlite3_column_blob(stmt, 0);
        int blen = sqlite3_column_bytes(stmt, 0);
        if (!blob || blen != 32) continue;
        if (used + 65 > cap) {
            size_t nc = cap * 2;
            uint8_t *nb = (uint8_t *)realloc(buf, nc);
            if (!nb) {
                free(buf);
                free(sb);
                sqlite3_finalize(stmt);
                return 0;
            }
            buf = nb;
            cap = nc;
        }
        bin32_to_hex64(blob, buf + used);
        used += 64;
        buf[used++] = '\n';
    }
    sqlite3_finalize(stmt);
    sb->data = buf;
    sb->len = used;
    out_len[0] = (uint64_t)used;
    return (uint64_t)(uintptr_t)sb;
}

void bl_chunk_idx_close(uint64_t handle) {
    BlChunkIdx *idx = (BlChunkIdx *)(uintptr_t)handle;
    if (!idx) return;
    if (idx->stmt_get) sqlite3_finalize(idx->stmt_get);
    if (idx->stmt_put) sqlite3_finalize(idx->stmt_put);
    if (idx->stmt_pack_get) sqlite3_finalize(idx->stmt_pack_get);
    if (idx->stmt_pack_ins) sqlite3_finalize(idx->stmt_pack_ins);
    if (idx->stmt_pack_touch) sqlite3_finalize(idx->stmt_pack_touch);
    if (idx->db) {
        (void)sqlite3_exec(idx->db, "PRAGMA wal_checkpoint(TRUNCATE);", NULL, NULL, NULL);
        sqlite3_close(idx->db);
    }
    free(idx);
}

/* ---------- 5. Streaming pwrite output file (bounded RAM restore) ---------- */

int64_t bl_out_open(const uint8_t *path_s, size_t path_n, uint64_t total_size) {
    char p[PATH_MAX];
    if (copy_path(p, path_s, path_n) != 0) return -1;
    int fd = open(p, O_CREAT | O_RDWR | O_TRUNC | O_NOFOLLOW, 0600);
    if (fd < 0) return -1;
    if (total_size > 0 && ftruncate(fd, (off_t)total_size) != 0) {
        close(fd);
        return -1;
    }
    return (int64_t)fd;
}

int32_t bl_out_pwrite(int64_t fd_i64, uint64_t offset, const uint8_t *buf, size_t buf_n) {
    if (fd_i64 < 0 || (!buf && buf_n > 0)) return -1;
    int fd = (int)fd_i64;
    size_t done = 0;
    while (done < buf_n) {
        ssize_t w = pwrite(fd, buf + done, buf_n - done, (off_t)(offset + done));
        if (w < 0) {
            if (errno == EINTR) continue;
            return -1;
        }
        if (w == 0) return -1;
        done += (size_t)w;
    }
    return 0;
}

int64_t bl_out_open_rw_existing(const uint8_t *path_s, size_t path_n, uint64_t total_size) {
    char p[PATH_MAX];
    if (copy_path(p, path_s, path_n) != 0) return -1;
    int fd = open(p, O_RDWR | O_NOFOLLOW, 0600);
    if (fd < 0) return -1;
    if (ftruncate(fd, (off_t)total_size) != 0) {
        close(fd);
        return -1;
    }
    return (int64_t)fd;
}

int32_t bl_out_close_nosync(int64_t fd_i64) {
    if (fd_i64 < 0) return -1;
    return close((int)fd_i64) == 0 ? 0 : -1;
}

int32_t bl_out_sync_close(int64_t fd_i64) {
    if (fd_i64 < 0) return -1;
    int fd = (int)fd_i64;
    int rc = 0;
#ifdef F_FULLFSYNC
    if (fcntl(fd, F_FULLFSYNC) != 0) {
        rc = fsync(fd);
    }
#else
    rc = fsync(fd);
#endif
    int crc = close(fd);
    return (rc == 0 && crc == 0) ? 0 : -1;
}

/* ---------- 6. Read-only T3 SQLite exporter for masked projection ---------- */

static int sqlite_table_exists(sqlite3 *db, const char *name) {
    sqlite3_stmt *stmt = NULL;
    int found = 0;
    if (sqlite3_prepare_v2(
            db,
            "SELECT 1 FROM sqlite_master WHERE type='table' AND name=?1 LIMIT 1;",
            -1,
            &stmt,
            NULL
        ) == SQLITE_OK) {
        sqlite3_bind_text(stmt, 1, name, -1, SQLITE_STATIC);
        if (sqlite3_step(stmt) == SQLITE_ROW) {
            found = 1;
        }
        sqlite3_finalize(stmt);
    }
    return found;
}

static int sqlite_column_exists(sqlite3 *db, const char *table_sql_name, const char *col_name) {
    char sql[256];
    if (snprintf(sql, sizeof(sql), "PRAGMA table_info('%s');", table_sql_name) >= (int)sizeof(sql)) {
        return 0;
    }
    sqlite3_stmt *stmt = NULL;
    int found = 0;
    if (sqlite3_prepare_v2(db, sql, -1, &stmt, NULL) == SQLITE_OK) {
        while (sqlite3_step(stmt) == SQLITE_ROW) {
            const char *name = (const char *)sqlite3_column_text(stmt, 1);
            if (name && strcmp(name, col_name) == 0) {
                found = 1;
                break;
            }
        }
        sqlite3_finalize(stmt);
    }
    return found;
}

typedef struct BlMemStr {
    uint8_t *data;
    size_t len;
    size_t cap;
    int oom;
} BlMemStr;

static void memstr_append(BlMemStr *m, const char *s, size_t n) {
    if (m->oom || n == 0) return;
    if (m->len + n > m->cap) {
        size_t new_cap = m->cap ? m->cap * 2 : 16384;
        while (new_cap < m->len + n) {
            if (new_cap > ((size_t)1 << 31)) {
                m->oom = 1;
                return;
            }
            new_cap *= 2;
        }
        uint8_t *nb = (uint8_t *)realloc(m->data, new_cap);
        if (!nb) {
            m->oom = 1;
            return;
        }
        m->data = nb;
        m->cap = new_cap;
    }
    memcpy(m->data + m->len, s, n);
    m->len += n;
}

static void memstr_puts(BlMemStr *m, const char *s) {
    if (s) memstr_append(m, s, strlen(s));
}

static void memstr_json_escaped(BlMemStr *m, const char *s) {
    memstr_append(m, "\"", 1);
    if (s) {
        for (const unsigned char *p = (const unsigned char *)s; *p != '\0'; p++) {
            unsigned char c = *p;
            if (c == '"') memstr_append(m, "\\\"", 2);
            else if (c == '\\') memstr_append(m, "\\\\", 2);
            else if (c == '\n') memstr_append(m, "\\n", 2);
            else if (c == '\r') memstr_append(m, "\\r", 2);
            else if (c == '\t') memstr_append(m, "\\t", 2);
            else if (c < 0x20) {
                char ubuf[8];
                snprintf(ubuf, sizeof(ubuf), "\\u%04x", (unsigned)c);
                memstr_append(m, ubuf, 6);
            } else {
                char ch = (char)c;
                memstr_append(m, &ch, 1);
            }
        }
    }
    memstr_append(m, "\"", 1);
}

/* Streaming per-thread T3 SQLite cursor (ZERO temp JSONL on SSD, ZERO 512 MiB
 * whole-DB RAM ceiling). Merge-joins `orchestration_v2_projection_threads` and
 * `orchestration_v2_projection_messages` in lockstep by `thread_id` so peak RAM
 * is bounded to a single thread regardless of total DB size.
 */
typedef struct BlT3Cursor {
    sqlite3 *db;
    sqlite3_stmt *stmt_threads;
    sqlite3_stmt *stmt_msgs;
    int has_t;
    int has_m;
    int failed;
    BlMemStr meta;
    BlMemStr cur;
} BlT3Cursor;

static int t3_step_stmt(sqlite3_stmt *stmt, int *has_row_out) {
    int rc = sqlite3_step(stmt);
    if (rc == SQLITE_ROW) {
        *has_row_out = 1;
        return 0;
    }
    *has_row_out = 0;
    return rc == SQLITE_DONE ? 0 : -1;
}

/* Opens a streaming per-thread T3 cursor.
 * Writes status_out[0]: 0 = opened T3 DB, 1 = not T3 / unsupported schema, -1 = error.
 */
uint64_t bl_t3_cursor_open(
    const uint8_t *db_s, size_t db_n,
    int32_t *status_out, size_t status_cap
) {
    if (!status_out || status_cap < 1) return 0;
    status_out[0] = -1;

    char db_p[PATH_MAX];
    char uri[PATH_MAX * 3 + 32];
    if (copy_path(db_p, db_s, db_n) != 0 || make_immutable_uri(uri, sizeof(uri), db_p) != 0) {
        return 0;
    }
    sqlite3 *db = NULL;
    if (sqlite3_open_v2(uri, &db, SQLITE_OPEN_READONLY | SQLITE_OPEN_URI, NULL) != SQLITE_OK) {
        if (db) sqlite3_close(db);
        return 0;
    }
    /* Bound SQLite's own page cache during read-only T3 export to ~8 MiB. */
    (void)sqlite3_exec(db, "PRAGMA cache_size = -8192;", NULL, NULL, NULL);

    if (!sqlite_table_exists(db, "orchestration_v2_projection_threads") ||
        !sqlite_table_exists(db, "orchestration_v2_projection_messages")) {
        sqlite3_close(db);
        status_out[0] = 1;
        return 0;
    }
    int has_projects = sqlite_table_exists(db, "projection_projects");
    int has_env = sqlite_table_exists(db, "t3_environment");
    int has_ship_rowid = sqlite_column_exists(
        db, "orchestration_v2_projection_messages", "message_rowid_in_t3_database"
    );
    int has_message_id = sqlite_column_exists(
        db, "orchestration_v2_projection_messages", "message_id"
    );

    BlT3Cursor *c = (BlT3Cursor *)calloc(1, sizeof(BlT3Cursor));
    if (!c) {
        sqlite3_close(db);
        return 0;
    }
    c->db = db;

    if (has_env) {
        sqlite3_stmt *es = NULL;
        if (sqlite3_prepare_v2(db, "SELECT environment_id FROM t3_environment LIMIT 1;", -1, &es, NULL) == SQLITE_OK) {
            if (sqlite3_step(es) == SQLITE_ROW) {
                const char *eid = (const char *)sqlite3_column_text(es, 0);
                memstr_puts(&c->meta, "{\"kind\":\"environment\",\"environment_id\":");
                memstr_json_escaped(&c->meta, eid ? eid : "");
                memstr_puts(&c->meta, "}\n");
            }
            sqlite3_finalize(es);
        }
    }

    if (has_projects) {
        sqlite3_stmt *ps = NULL;
        if (sqlite3_prepare_v2(db, "SELECT project_id, title, workspace_root FROM projection_projects ORDER BY project_id;", -1, &ps, NULL) == SQLITE_OK) {
            while (sqlite3_step(ps) == SQLITE_ROW) {
                const char *pid = (const char *)sqlite3_column_text(ps, 0);
                const char *title = (const char *)sqlite3_column_text(ps, 1);
                const char *root = (const char *)sqlite3_column_text(ps, 2);
                memstr_puts(&c->meta, "{\"kind\":\"project\",\"project_id\":");
                memstr_json_escaped(&c->meta, pid ? pid : "");
                memstr_puts(&c->meta, ",\"title\":");
                memstr_json_escaped(&c->meta, title ? title : "");
                memstr_puts(&c->meta, ",\"workspace_root\":");
                memstr_json_escaped(&c->meta, root ? root : "");
                memstr_puts(&c->meta, "}\n");
            }
            sqlite3_finalize(ps);
        }
    }

    if (sqlite3_prepare_v2(
            db,
            "SELECT thread_id, payload_json FROM orchestration_v2_projection_threads ORDER BY thread_id;",
            -1,
            &c->stmt_threads,
            NULL
        ) != SQLITE_OK) {
        free(c->meta.data);
        sqlite3_close(db);
        free(c);
        status_out[0] = 1;
        return 0;
    }

    const char *msg_sql = NULL;
    if (has_ship_rowid && has_message_id) {
        msg_sql = "SELECT message_rowid_in_t3_database, message_id, thread_id, role, created_at, payload_json "
                  "FROM orchestration_v2_projection_messages "
                  "ORDER BY thread_id, created_at, message_id;";
    } else if (has_ship_rowid) {
        msg_sql = "SELECT message_rowid_in_t3_database, '', thread_id, role, created_at, payload_json "
                  "FROM orchestration_v2_projection_messages "
                  "ORDER BY thread_id, created_at, message_rowid_in_t3_database;";
    } else if (has_message_id) {
        msg_sql = "SELECT rowid, message_id, thread_id, role, created_at, payload_json "
                  "FROM orchestration_v2_projection_messages "
                  "ORDER BY thread_id, created_at, message_id;";
    } else {
        msg_sql = "SELECT rowid, '', thread_id, role, created_at, payload_json "
                  "FROM orchestration_v2_projection_messages "
                  "ORDER BY thread_id, created_at, rowid;";
    }
    if (sqlite3_prepare_v2(db, msg_sql, -1, &c->stmt_msgs, NULL) != SQLITE_OK) {
        sqlite3_finalize(c->stmt_threads);
        free(c->meta.data);
        sqlite3_close(db);
        free(c);
        status_out[0] = 1;
        return 0;
    }

    if (c->meta.oom || t3_step_stmt(c->stmt_threads, &c->has_t) != 0 || t3_step_stmt(c->stmt_msgs, &c->has_m) != 0) {
        sqlite3_finalize(c->stmt_threads);
        sqlite3_finalize(c->stmt_msgs);
        free(c->meta.data);
        sqlite3_close(db);
        free(c);
        status_out[0] = -1;
        return 0;
    }

    status_out[0] = 0;
    return (uint64_t)(uintptr_t)c;
}

uint64_t bl_t3_cursor_meta_len(uint64_t handle) {
    BlT3Cursor *c = (BlT3Cursor *)(uintptr_t)handle;
    return c ? (uint64_t)c->meta.len : 0;
}

int32_t bl_t3_cursor_meta_copy(uint64_t handle, uint8_t *dst, size_t dst_cap) {
    BlT3Cursor *c = (BlT3Cursor *)(uintptr_t)handle;
    if (!c) return -1;
    if (c->meta.len == 0) return 0;
    if (!dst || dst_cap < c->meta.len) return -1;
    memcpy(dst, c->meta.data, c->meta.len);
    free(c->meta.data);
    c->meta.data = NULL;
    c->meta.len = 0;
    c->meta.cap = 0;
    return 0;
}

/* Advances cursor by ONE thread, writing that thread's JSONL (1 thread row + its
 * messages) into `c->cur`. Returns: 1 = thread ready (length in out_len[0]),
 * 0 = EOF, -1 = error.
 */
int32_t bl_t3_cursor_next_thread(uint64_t handle, uint64_t *out_len, size_t out_len_cap) {
    BlT3Cursor *c = (BlT3Cursor *)(uintptr_t)handle;
    if (!c || c->failed || !out_len || out_len_cap < 1) return -1;
    out_len[0] = 0;
    if (!c->has_t && !c->has_m) return 0;

    const char *t_tid = c->has_t ? (const char *)sqlite3_column_text(c->stmt_threads, 0) : NULL;
    const char *m_tid = c->has_m ? (const char *)sqlite3_column_text(c->stmt_msgs, 2) : NULL;
    if (c->has_t && !t_tid) t_tid = "";
    if (c->has_m && !m_tid) m_tid = "";

    const char *pick = NULL;
    if (c->has_t && !c->has_m) {
        pick = t_tid;
    } else if (!c->has_t && c->has_m) {
        pick = m_tid;
    } else {
        pick = (strcmp(t_tid, m_tid) <= 0) ? t_tid : m_tid;
    }

    size_t tid_len = strlen(pick);
    char *cur_tid = (char *)malloc(tid_len + 1);
    if (!cur_tid) {
        c->failed = 1;
        return -1;
    }
    memcpy(cur_tid, pick, tid_len + 1);

    c->cur.len = 0;
    c->cur.oom = 0;

    while (c->has_t) {
        const char *rt = (const char *)sqlite3_column_text(c->stmt_threads, 0);
        if (!rt) rt = "";
        if (strcmp(rt, cur_tid) != 0) break;
        const char *payload = (const char *)sqlite3_column_text(c->stmt_threads, 1);
        memstr_puts(&c->cur, "{\"kind\":\"thread\",\"thread_id\":");
        memstr_json_escaped(&c->cur, rt);
        memstr_puts(&c->cur, ",\"payload\":");
        memstr_json_escaped(&c->cur, payload ? payload : "");
        memstr_puts(&c->cur, "}\n");
        if (t3_step_stmt(c->stmt_threads, &c->has_t) != 0) {
            free(cur_tid);
            c->failed = 1;
            return -1;
        }
    }

    while (c->has_m) {
        const char *mt = (const char *)sqlite3_column_text(c->stmt_msgs, 2);
        if (!mt) mt = "";
        if (strcmp(mt, cur_tid) != 0) break;
        sqlite3_int64 rid = sqlite3_column_int64(c->stmt_msgs, 0);
        const char *mid = (const char *)sqlite3_column_text(c->stmt_msgs, 1);
        const char *role = (const char *)sqlite3_column_text(c->stmt_msgs, 3);
        const char *cat = (const char *)sqlite3_column_text(c->stmt_msgs, 4);
        const char *payload = (const char *)sqlite3_column_text(c->stmt_msgs, 5);
        char rbuf[48];
        snprintf(rbuf, sizeof(rbuf), "%lld", (long long)rid);
        memstr_puts(&c->cur, "{\"kind\":\"message\",\"row_id\":\"");
        memstr_puts(&c->cur, rbuf);
        memstr_puts(&c->cur, "\",\"message_id\":");
        memstr_json_escaped(&c->cur, mid ? mid : "");
        memstr_puts(&c->cur, ",\"thread_id\":");
        memstr_json_escaped(&c->cur, mt);
        memstr_puts(&c->cur, ",\"role\":");
        memstr_json_escaped(&c->cur, role ? role : "");
        memstr_puts(&c->cur, ",\"created_at\":");
        memstr_json_escaped(&c->cur, cat ? cat : "");
        memstr_puts(&c->cur, ",\"payload\":");
        memstr_json_escaped(&c->cur, payload ? payload : "");
        memstr_puts(&c->cur, "}\n");
        if (t3_step_stmt(c->stmt_msgs, &c->has_m) != 0) {
            free(cur_tid);
            c->failed = 1;
            return -1;
        }
    }

    free(cur_tid);
    if (c->cur.oom) {
        c->failed = 1;
        return -1;
    }
    out_len[0] = (uint64_t)c->cur.len;
    return 1;
}

int32_t bl_t3_cursor_copy(uint64_t handle, uint8_t *dst, size_t dst_cap) {
    BlT3Cursor *c = (BlT3Cursor *)(uintptr_t)handle;
    if (!c) return -1;
    if (c->cur.len > 0) {
        if (!dst || dst_cap < c->cur.len) return -1;
        memcpy(dst, c->cur.data, c->cur.len);
    }
    c->cur.len = 0;
    /* Release oversized single-thread buffer immediately so RSS stays flat. */
    if (c->cur.cap > 4 * 1024 * 1024) {
        free(c->cur.data);
        c->cur.data = NULL;
        c->cur.cap = 0;
    }
    return 0;
}

void bl_t3_cursor_close(uint64_t handle) {
    BlT3Cursor *c = (BlT3Cursor *)(uintptr_t)handle;
    if (!c) return;
    if (c->stmt_threads) sqlite3_finalize(c->stmt_threads);
    if (c->stmt_msgs) sqlite3_finalize(c->stmt_msgs);
    if (c->db) sqlite3_close(c->db);
    free(c->meta.data);
    free(c->cur.data);
    free(c);
}

/* ---------- 7. Append-only private file, atomic rename, realpath ---------- */

int32_t bl_append_file_private(const uint8_t *path_s, size_t path_n, const uint8_t *buf, size_t buf_n) {
    char p[PATH_MAX];
    if (copy_path(p, path_s, path_n) != 0) return -1;
    int fd = open(p, O_CREAT | O_WRONLY | O_APPEND | O_NOFOLLOW, 0600);
    if (fd < 0) return -1;
    size_t done = 0;
    while (done < buf_n) {
        ssize_t w = write(fd, buf + done, buf_n - done);
        if (w < 0) {
            if (errno == EINTR) continue;
            close(fd);
            return -1;
        }
        if (w == 0) {
            close(fd);
            return -1;
        }
        done += (size_t)w;
    }
    return close(fd) == 0 ? 0 : -1;
}

int32_t bl_rename_atomic(const uint8_t *src_s, size_t src_n, const uint8_t *dst_s, size_t dst_n) {
    char src[PATH_MAX];
    char dst[PATH_MAX];
    if (copy_path(src, src_s, src_n) != 0 || copy_path(dst, dst_s, dst_n) != 0) {
        return -1;
    }
    return rename(src, dst) == 0 ? 0 : -1;
}

int64_t bl_realpath_buf(const uint8_t *path_s, size_t path_n, uint8_t *out, size_t out_cap) {
    char p[PATH_MAX];
    char resolved[PATH_MAX];
    if (copy_path(p, path_s, path_n) != 0 || !out || out_cap == 0) {
        return -1;
    }
    if (!realpath(p, resolved)) {
        return -1;
    }
    size_t n = strlen(resolved);
    if (n > out_cap) {
        return -1;
    }
    memcpy(out, resolved, n);
    return (int64_t)n;
}

int64_t bl_file_ctime_ns(const uint8_t *path_s, size_t path_n) {
    char p[PATH_MAX];
    struct stat st;
    if (copy_path(p, path_s, path_n) != 0 || lstat(p, &st) != 0) {
        return -1;
    }
#ifdef __APPLE__
    return (int64_t)st.st_ctimespec.tv_sec * 1000000000LL + (int64_t)st.st_ctimespec.tv_nsec;
#else
    return (int64_t)st.st_ctim.tv_sec * 1000000000LL + (int64_t)st.st_ctim.tv_nsec;
#endif
}

/* ---------- 8. Exclusive per-stream POSIX flock & host identity ---------- */

int64_t bl_lock_open(const uint8_t *path_s, size_t path_n) {
    char p[PATH_MAX];
    if (copy_path(p, path_s, path_n) != 0) {
        return -1;
    }
    int fd = open(p, O_CREAT | O_RDWR | O_NOFOLLOW, 0600);
    if (fd < 0) {
        return -1;
    }
    while (flock(fd, LOCK_EX) != 0) {
        if (errno == EINTR) {
            continue;
        }
        close(fd);
        return -1;
    }
    return (int64_t)fd;
}

int64_t bl_lock_open_shared(const uint8_t *path_s, size_t path_n) {
    char p[PATH_MAX];
    if (copy_path(p, path_s, path_n) != 0) {
        return -1;
    }
    int fd = open(p, O_CREAT | O_RDWR | O_NOFOLLOW, 0600);
    if (fd < 0) {
        return -1;
    }
    while (flock(fd, LOCK_SH) != 0) {
        if (errno == EINTR) {
            continue;
        }
        close(fd);
        return -1;
    }
    return (int64_t)fd;
}

/* Non-blocking exclusive lock: returns fd >= 0 on success, -2 if busy (EWOULDBLOCK), -1 on error. */
int64_t bl_lock_try_open_exclusive(const uint8_t *path_s, size_t path_n) {
    char p[PATH_MAX];
    if (copy_path(p, path_s, path_n) != 0) {
        return -1;
    }
    int fd = open(p, O_CREAT | O_RDWR | O_NOFOLLOW, 0600);
    if (fd < 0) {
        return -1;
    }
    while (flock(fd, LOCK_EX | LOCK_NB) != 0) {
        if (errno == EINTR) {
            continue;
        }
        int err = errno;
        close(fd);
        return (err == EWOULDBLOCK || err == EAGAIN) ? -2 : -1;
    }
    return (int64_t)fd;
}

void bl_lock_close(int64_t fd_i64) {
    if (fd_i64 < 0) {
        return;
    }
    int fd = (int)fd_i64;
    (void)flock(fd, LOCK_UN);
    (void)close(fd);
}

int64_t bl_host_identity(uint8_t *out, size_t out_cap) {
    if (!out || out_cap == 0) {
        return -1;
    }
    char host[256];
    memset(host, 0, sizeof(host));
    if (gethostname(host, sizeof(host) - 1) != 0) {
        snprintf(host, sizeof(host), "unknown");
    }
    struct stat st;
    uint64_t rdev = 0;
    uint64_t rino = 0;
    if (stat("/", &st) == 0) {
        rdev = (uint64_t)st.st_dev;
        rino = (uint64_t)st.st_ino;
    }
    char buf[384];
    int n = snprintf(buf, sizeof(buf), "%s:%llu:%llu", host, (unsigned long long)rdev, (unsigned long long)rino);
    if (n <= 0 || (size_t)n > out_cap || (size_t)n >= sizeof(buf)) {
        return -1;
    }
    memcpy(out, buf, (size_t)n);
    return (int64_t)n;
}

/* Strictly exclusive empty file creation (O_CREAT | O_EXCL | O_NOFOLLOW) used
 * to probe destination filesystem collisions (case-folding, Unicode normalization).
 * Returns 0 on created, 1 on EEXIST collision, -1 on other error.
 */
int32_t bl_create_excl_empty(const uint8_t *path_s, size_t path_n) {
    char p[PATH_MAX];
    if (copy_path(p, path_s, path_n) != 0) {
        return -1;
    }
    int fd = open(p, O_CREAT | O_EXCL | O_WRONLY | O_NOFOLLOW, 0600);
    if (fd < 0) {
        return errno == EEXIST ? 1 : -1;
    }
    (void)close(fd);
    return 0;
}

/* ---------- 9. Local-time RFC3339 timestamp formatting (POSIX-portable) ---------- */

static int64_t bl_days_from_civil(int64_t y, unsigned m, unsigned d) {
    y -= (m <= 2) ? 1 : 0;
    const int64_t era = (y >= 0 ? y : y - 399) / 400;
    const unsigned yoe = (unsigned)(y - era * 400);
    const unsigned doy = (153 * (m + (m > 2 ? (unsigned)-3 : 9)) + 2) / 5 + d - 1;
    const unsigned doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    return era * 146097 + (int64_t)doe - 719468;
}

static int parse_digits_u(const uint8_t *s, size_t pos, size_t len, unsigned *out) {
    unsigned v = 0;
    for (size_t i = 0; i < len; i++) {
        uint8_t c = s[pos + i];
        if (c < '0' || c > '9') return -1;
        v = v * 10u + (unsigned)(c - '0');
    }
    *out = v;
    return 0;
}

static int64_t format_epoch_local(time_t t, uint8_t *out, size_t out_cap) {
    if (!out || out_cap < 25) return -1;
    struct tm loc;
    if (!localtime_r(&t, &loc)) return -1;
    int64_t ly = (int64_t)loc.tm_year + 1900;
    unsigned lm = (unsigned)loc.tm_mon + 1u;
    unsigned ld = (unsigned)loc.tm_mday;
    int64_t local_as_utc = bl_days_from_civil(ly, lm, ld) * 86400LL
        + (int64_t)loc.tm_hour * 3600LL
        + (int64_t)loc.tm_min * 60LL
        + (int64_t)loc.tm_sec;
    int64_t off_sec = local_as_utc - (int64_t)t;
    char sign = '+';
    if (off_sec < 0) {
        sign = '-';
        off_sec = -off_sec;
    }
    int off_h = (int)(off_sec / 3600LL);
    int off_m = (int)((off_sec % 3600LL) / 60LL);
    char buf[32];
    int n = snprintf(
        buf,
        sizeof(buf),
        "%04d-%02d-%02d %02d:%02d:%02d%c%02d:%02d",
        loc.tm_year + 1900,
        loc.tm_mon + 1,
        loc.tm_mday,
        loc.tm_hour,
        loc.tm_min,
        loc.tm_sec,
        sign,
        off_h,
        off_m
    );
    if (n <= 0 || (size_t)n > out_cap || (size_t)n >= sizeof(buf)) {
        return -1;
    }
    memcpy(out, buf, (size_t)n);
    return (int64_t)n;
}

int32_t bl_set_timezone(const uint8_t *tz_s, size_t tz_n) {
    if (!tz_s || tz_n == 0) return 0;
    if (tz_n >= 128 || memchr(tz_s, 0, tz_n) != NULL) return -1;
    char buf[128];
    memcpy(buf, tz_s, tz_n);
    buf[tz_n] = '\0';
    if (strstr(buf, "..") != NULL) return -1;
    if (setenv("TZ", buf, 1) != 0) return -1;
    tzset();
    return 0;
}

/* Parses strict RFC3339/RFC3339Nano timestamp and formats in local time as
 * `YYYY-MM-DD HH:MM:SS±HH:MM` (matching Go `time.RFC3339Nano` -> `2006-01-02 15:04:05-07:00`).
 * Returns formatted byte length (25) on success, or -1 if input is not valid RFC3339.
 */
int64_t bl_format_local_rfc3339(
    const uint8_t *ts_s, size_t ts_n,
    uint8_t *out, size_t out_cap
) {
    if (!ts_s || ts_n < 20 || !out || out_cap < 25) return -1;
    if (ts_s[4] != '-' || ts_s[7] != '-' ||
        (ts_s[10] != 'T' && ts_s[10] != 't' && ts_s[10] != ' ') ||
        ts_s[13] != ':' || ts_s[16] != ':') {
        return -1;
    }
    unsigned y = 0, mo = 0, d = 0, hh = 0, mm = 0, ss = 0;
    if (parse_digits_u(ts_s, 0, 4, &y) != 0 ||
        parse_digits_u(ts_s, 5, 2, &mo) != 0 ||
        parse_digits_u(ts_s, 8, 2, &d) != 0 ||
        parse_digits_u(ts_s, 11, 2, &hh) != 0 ||
        parse_digits_u(ts_s, 14, 2, &mm) != 0 ||
        parse_digits_u(ts_s, 17, 2, &ss) != 0) {
        return -1;
    }
    if (mo < 1 || mo > 12 || d < 1 || d > 31 || hh > 23 || mm > 59 || ss > 60) {
        return -1;
    }
    size_t pos = 19;
    if (pos < ts_n && ts_s[pos] == '.') {
        pos++;
        size_t frac_start = pos;
        while (pos < ts_n && ts_s[pos] >= '0' && ts_s[pos] <= '9') {
            pos++;
        }
        if (pos == frac_start) return -1;
    }
    if (pos >= ts_n) return -1;
    int64_t in_off_sec = 0;
    if (ts_s[pos] == 'Z' || ts_s[pos] == 'z') {
        pos++;
    } else if (ts_s[pos] == '+' || ts_s[pos] == '-') {
        int sign = (ts_s[pos] == '-') ? -1 : 1;
        pos++;
        unsigned oh = 0, om = 0;
        if (pos + 5 == ts_n && ts_s[pos + 2] == ':') {
            if (parse_digits_u(ts_s, pos, 2, &oh) != 0 ||
                parse_digits_u(ts_s, pos + 3, 2, &om) != 0) {
                return -1;
            }
            pos += 5;
        } else if (pos + 4 == ts_n) {
            if (parse_digits_u(ts_s, pos, 2, &oh) != 0 ||
                parse_digits_u(ts_s, pos + 2, 2, &om) != 0) {
                return -1;
            }
            pos += 4;
        } else {
            return -1;
        }
        if (oh > 23 || om > 59) return -1;
        in_off_sec = (int64_t)sign * ((int64_t)oh * 3600LL + (int64_t)om * 60LL);
    } else {
        return -1;
    }
    if (pos != ts_n) return -1;

    int64_t epoch_sec = bl_days_from_civil((int64_t)y, mo, d) * 86400LL
        + (int64_t)hh * 3600LL
        + (int64_t)mm * 60LL
        + (int64_t)(ss == 60 ? 59 : ss)
        - in_off_sec;
    return format_epoch_local((time_t)epoch_sec, out, out_cap);
}

int64_t bl_format_local_now(uint8_t *out, size_t out_cap) {
    return format_epoch_local(time(NULL), out, out_cap);
}

int64_t bl_format_epoch_ns_local(int64_t unix_ns, uint8_t *out, size_t out_cap) {
    if (unix_ns <= 0) return -1;
    return format_epoch_local((time_t)(unix_ns / 1000000000LL), out, out_cap);
}
