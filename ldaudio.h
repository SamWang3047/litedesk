// 原生音频（WASAPI）：系统声音采集（排除本进程）、麦克风采集、播放。
// 统一 48kHz、16 位整数；系统声音和播放是双声道，麦克风是单声道。每个设备只能在打开它的那个线程上使用。
#pragma once
#include <stdint.h>

typedef struct la_dev la_dev;

// exclude_self=1：采集除本程序以外所有程序的声音（避免把别人的语音再传回去）。
// 系统不支持时自动退回普通环回采集，*excluded 置 0。
int la_open_loopback(int exclude_self, int *excluded, la_dev **out, char *err, int errlen);
int la_open_mic(la_dev **out, char *err, int errlen);
int la_open_render(la_dev **out, char *err, int errlen);

// 读取采集到的帧（交错 int16）。返回帧数，0 = 超时，<0 = 设备失效需要重开。
int la_read(la_dev *d, int16_t *buf, int max_frames, int timeout_ms);
// 写入播放帧，返回实际接受的帧数（缓冲满时少于 frames）。
int la_write(la_dev *d, const int16_t *buf, int frames);
// 播放缓冲里还没播完的帧数。
int la_queued(la_dev *d);
void la_close(la_dev *d);
