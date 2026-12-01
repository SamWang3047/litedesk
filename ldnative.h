// 原生采屏 + 硬件 H.264 编码（不依赖 ffmpeg）。所有函数都必须在同一个 OS 线程上调用。
#pragma once
#include <stdint.h>

typedef struct ld_enc ld_enc;

// profile: 66 = Baseline, 77 = Main, 100 = High；max_height > 0 时把画面等比缩到这个高度以内（0 = 原始分辨率）
int ld_open(int adapter, int output, int fps, int kbps, int profile, int max_height, ld_enc **out, char *err, int errlen);

// 取下一帧编码结果（Annex-B 字节流）。返回 1 有数据，0 超时（屏幕没变化），<0 需要重新打开。
// data 指向内部缓冲，下次调用前有效。
int ld_next(ld_enc *e, int timeout_ms, uint8_t **data, int *len, int *keyframe);

void ld_force_idr(ld_enc *e);
void ld_set_bitrate(ld_enc *e, int kbps);
void ld_set_fps(ld_enc *e, int fps);
const char *ld_name(ld_enc *e);
const char *ld_error(ld_enc *e);
void ld_size(ld_enc *e, int *w, int *h);
void ld_close(ld_enc *e);
