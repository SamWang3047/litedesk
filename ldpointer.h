// 多光标的本机部分：一个后台线程，
//   1. 用 Raw Input 监听本机的物理鼠标（SendInput 注入的事件 hDevice 为空，能区分开），
//      用来判断被控端本人是不是正在用鼠标；
//   2. 在本机屏幕上画远程用户的彩色光标（置顶、鼠标穿透、不被截屏/采屏捕获的小窗口）。
#pragma once
#include <stdint.h>

#define LP_SLOTS 8

// overlay=1 时尝试启用本机光标显示。返回 0 表示成功（鼠标监听已就绪）。
int lp_start(int overlay, char *err, int errlen);
// 本机光标显示是否可用（需要 Windows 10 2004 及以上，才能把窗口排除在采屏之外）。
int lp_overlay_ok(void);
// 距离本机最近一次物理鼠标输入的毫秒数（从没动过时是一个很大的数），buttons = 物理按住的键（位掩码）。
void lp_host_input(int64_t *idle_ms, int *buttons);
// 设置第 slot 个远程光标。x/y 是屏幕物理像素坐标（光标尖端）。name 为 UTF-16，len 个字符。
void lp_set(int slot, int visible, int x, int y, uint32_t rgb, const uint16_t *name, int len);
