// SHA-256 / HMAC / PBKDF2 的纯 JS 实现。
// 为什么不用 crypto.subtle：局域网里用 http://192.168.x.x 打开时不是“安全上下文”，浏览器不提供 crypto.subtle。
// PBKDF2 内层循环直接操作字状态（每轮只做 2 次压缩），10 万轮在普通电脑上约 0.1–0.3 秒。
(function (g) {
  'use strict';
  const K = new Int32Array([
    0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
    0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
    0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
    0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
    0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
    0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
    0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
    0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2]);
  const IV = new Int32Array([0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a, 0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19]);
  const W = new Int32Array(64);

  // 用 W[0..15] 作为消息块，原地更新状态 H。
  function compress(H) {
    for (let i = 16; i < 64; i++) {
      const a = W[i - 15], b = W[i - 2];
      const s0 = ((a >>> 7) | (a << 25)) ^ ((a >>> 18) | (a << 14)) ^ (a >>> 3);
      const s1 = ((b >>> 17) | (b << 15)) ^ ((b >>> 19) | (b << 13)) ^ (b >>> 10);
      W[i] = (W[i - 16] + s0 + W[i - 7] + s1) | 0;
    }
    let a = H[0], b = H[1], c = H[2], d = H[3], e = H[4], f = H[5], gg = H[6], h = H[7];
    for (let i = 0; i < 64; i++) {
      const S1 = ((e >>> 6) | (e << 26)) ^ ((e >>> 11) | (e << 21)) ^ ((e >>> 25) | (e << 7));
      const t1 = (h + S1 + ((e & f) ^ (~e & gg)) + K[i] + W[i]) | 0;
      const S0 = ((a >>> 2) | (a << 30)) ^ ((a >>> 13) | (a << 19)) ^ ((a >>> 22) | (a << 10));
      const t2 = (S0 + ((a & b) ^ (a & c) ^ (b & c))) | 0;
      h = gg; gg = f; f = e; e = (d + t1) | 0; d = c; c = b; b = a; a = (t1 + t2) | 0;
    }
    H[0] = (H[0] + a) | 0; H[1] = (H[1] + b) | 0; H[2] = (H[2] + c) | 0; H[3] = (H[3] + d) | 0;
    H[4] = (H[4] + e) | 0; H[5] = (H[5] + f) | 0; H[6] = (H[6] + gg) | 0; H[7] = (H[7] + h) | 0;
  }

  function loadBlock(bytes, off) {
    for (let i = 0; i < 16; i++) {
      const j = off + 4 * i;
      W[i] = (bytes[j] << 24) | (bytes[j + 1] << 16) | (bytes[j + 2] << 8) | bytes[j + 3];
    }
  }

  // 在已处理 prefixLen 字节（64 的倍数）的状态 H 上，继续处理 bytes 并做收尾填充。
  function finish(H, bytes, prefixLen) {
    const padLen = ((bytes.length + 9 + 63) >> 6) << 6;
    const buf = new Uint8Array(padLen);
    buf.set(bytes);
    buf[bytes.length] = 0x80;
    const bits = (prefixLen + bytes.length) * 8;
    const hi = Math.floor(bits / 0x100000000), lo = bits >>> 0;
    buf[padLen - 8] = hi >>> 24; buf[padLen - 7] = (hi >>> 16) & 255; buf[padLen - 6] = (hi >>> 8) & 255; buf[padLen - 5] = hi & 255;
    buf[padLen - 4] = lo >>> 24; buf[padLen - 3] = (lo >>> 16) & 255; buf[padLen - 2] = (lo >>> 8) & 255; buf[padLen - 1] = lo & 255;
    for (let off = 0; off < padLen; off += 64) { loadBlock(buf, off); compress(H); }
    return H;
  }

  function toBytes(H) {
    const out = new Uint8Array(32);
    for (let i = 0; i < 8; i++) {
      out[4 * i] = H[i] >>> 24; out[4 * i + 1] = (H[i] >>> 16) & 255; out[4 * i + 2] = (H[i] >>> 8) & 255; out[4 * i + 3] = H[i] & 255;
    }
    return out;
  }

  function sha256(bytes) { return toBytes(finish(IV.slice(), bytes, 0)); }

  function hmacStates(key) {
    if (key.length > 64) key = sha256(key);
    const ip = new Uint8Array(64), op = new Uint8Array(64);
    for (let i = 0; i < 64; i++) { const k = i < key.length ? key[i] : 0; ip[i] = k ^ 0x36; op[i] = k ^ 0x5c; }
    const hi = IV.slice(); loadBlock(ip, 0); compress(hi);
    const ho = IV.slice(); loadBlock(op, 0); compress(ho);
    return [hi, ho];
  }

  function hmac(key, msg) {
    const [hi, ho] = hmacStates(key);
    return toBytes(finish(ho, toBytes(finish(hi, msg, 64)), 64));
  }

  function pbkdf2(pw, salt, iter, dkLen) {
    const [hi, ho] = hmacStates(pw);
    const out = new Uint8Array(dkLen);
    const inner = new Int32Array(8), U = new Int32Array(8), T = new Int32Array(8);
    for (let bi = 1; bi <= Math.ceil(dkLen / 32); bi++) {
      const s = new Uint8Array(salt.length + 4);
      s.set(salt);
      s[salt.length] = bi >>> 24; s[salt.length + 1] = (bi >>> 16) & 255; s[salt.length + 2] = (bi >>> 8) & 255; s[salt.length + 3] = bi & 255;
      U.set(finish(ho.slice(), toBytes(finish(hi.slice(), s, 64)), 64));
      T.set(U);
      for (let j = 1; j < iter; j++) {
        // HMAC(pw, U)：内外两层各只剩一个块（64 字节密钥块已预先压缩），消息总长 96 字节 = 768 bit。
        inner.set(hi);
        for (let i = 0; i < 8; i++) W[i] = U[i];
        W[8] = 0x80000000; W[9] = 0; W[10] = 0; W[11] = 0; W[12] = 0; W[13] = 0; W[14] = 0; W[15] = 768;
        compress(inner);
        U.set(ho);
        for (let i = 0; i < 8; i++) W[i] = inner[i];
        W[8] = 0x80000000; W[9] = 0; W[10] = 0; W[11] = 0; W[12] = 0; W[13] = 0; W[14] = 0; W[15] = 768;
        compress(U);
        for (let i = 0; i < 8; i++) T[i] ^= U[i];
      }
      const tb = toBytes(T);
      for (let i = 0; i < 32 && (bi - 1) * 32 + i < dkLen; i++) out[(bi - 1) * 32 + i] = tb[i];
    }
    return out;
  }

  const enc = new TextEncoder();
  const utf8 = (s) => enc.encode(s);

  // 与 Go 端 macFields 一致：每个字段 = 4 字节大端长度 + UTF-8 内容。
  function macFields(key, fields) {
    const parts = fields.map(utf8);
    const buf = new Uint8Array(parts.reduce((n, p) => n + 4 + p.length, 0));
    let o = 0;
    for (const p of parts) {
      buf[o] = p.length >>> 24; buf[o + 1] = (p.length >>> 16) & 255; buf[o + 2] = (p.length >>> 8) & 255; buf[o + 3] = p.length & 255;
      buf.set(p, o + 4);
      o += 4 + p.length;
    }
    return hmac(key, buf);
  }

  function b64(bytes) { let s = ''; for (const b of bytes) s += String.fromCharCode(b); return btoa(s); }
  function b64dec(s) { const bin = atob(s); const out = new Uint8Array(bin.length); for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i); return out; }

  function verifyMac(key, macB64, fields) {
    let got;
    try { got = b64dec(macB64 || ''); } catch (e) { return false; }
    const want = macFields(key, fields);
    if (got.length !== want.length) return false;
    let diff = 0;
    for (let i = 0; i < want.length; i++) diff |= got[i] ^ want[i];
    return diff === 0;
  }

  function randomBytes(n) { return g.crypto.getRandomValues(new Uint8Array(n)); }

  const LD = { sha256, hmac, pbkdf2, macFields, verifyMac, b64, b64dec, utf8, randomBytes };
  g.LD = LD;
  if (typeof module !== 'undefined') module.exports = LD;
})(typeof window !== 'undefined' ? window : globalThis);
