// 打包 dist/<os>-<arch>/ 下的产物成发布资产 + SHA256SUMS。
//
//   node script/package.mjs v1.4.2   （或 task package TAG=v1.4.2）
//
// 为什么不用系统 tar/zip：Windows 自带的 bsdtar 不支持 --mode，打出来的
// tar.gz 里 `acp-agent` 是 0666（用户解开后不能直接运行，v1.4.1 就是这样
// 发出去的）；zip 也没有可用的命令行。这里手写 ustar + zip 头，只依赖
// node 标准库，格式可控、结果可重复。
import { createHash } from 'node:crypto';
import { readFileSync, writeFileSync, statSync } from 'node:fs';
import { deflateRawSync, gzipSync } from 'node:zlib';
import path from 'node:path';

const TAG = process.argv[2];
if (!TAG || !/^v\d+\.\d+\.\d+$/.test(TAG)) {
  console.error('用法: node script/package.mjs vX.Y.Z');
  process.exit(1);
}
const DIST = 'dist';
const TARGETS = [
  ['linux', 'amd64'],
  ['linux', 'arm64'],
  ['darwin', 'amd64'],
  ['darwin', 'arm64'],
  ['windows', 'amd64'],
];

// ── ustar ────────────────────────────────────────────────────────────────
// 只写一个普通文件条目：mode 0755、uid/gid 0、mtime 用文件时间。
// 校验和字段先填空格再回填，这是 tar 的规定。
function tarHeader(name, size, mtime) {
  const h = Buffer.alloc(512, 0);
  const put = (str, off, len) => h.write(str, off, len, 'utf8');
  const oct = (n, off, len) => put(n.toString(8).padStart(len - 1, '0') + '\0', off, len);
  put(name, 0, 100);
  oct(0o755, 100, 8); // mode
  oct(0, 108, 8); // uid
  oct(0, 116, 8); // gid
  oct(size, 124, 12);
  oct(mtime, 136, 12);
  h.fill(0x20, 148, 156); // 校验和占位
  put('0', 156, 1); // typeflag: 普通文件
  put('ustar\0' + '00', 257, 8);
  put('root', 265, 32);
  put('root', 297, 32);
  let sum = 0;
  for (const b of h) sum += b;
  put(sum.toString(8).padStart(6, '0') + '\0 ', 148, 8);
  return h;
}

function tarGz(name, content, mtime) {
  const pad = Buffer.alloc((512 - (content.length % 512)) % 512, 0);
  const end = Buffer.alloc(1024, 0); // 两个 512 字节全零块收尾
  return gzipSync(Buffer.concat([tarHeader(name, content.length, mtime), content, pad, end]), {
    level: 9,
  });
}

// ── zip ──────────────────────────────────────────────────────────────────
const CRC_TABLE = (() => {
  const t = new Uint32Array(256);
  for (let i = 0; i < 256; i++) {
    let c = i;
    for (let k = 0; k < 8; k++) c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
    t[i] = c >>> 0;
  }
  return t;
})();

function crc32(buf) {
  let c = 0xffffffff;
  for (const b of buf) c = CRC_TABLE[(c ^ b) & 0xff] ^ (c >>> 8);
  return (c ^ 0xffffffff) >>> 0;
}

function zip(name, content, mtime) {
  const d = new Date(mtime * 1000);
  const dosTime = (d.getHours() << 11) | (d.getMinutes() << 5) | (d.getSeconds() >> 1);
  const dosDate = ((d.getFullYear() - 1980) << 9) | ((d.getMonth() + 1) << 5) | d.getDate();
  const csize = deflateRawSync(content, { level: 9 });
  const crc = crc32(content);
  const fname = Buffer.from(name, 'utf8');

  const local = Buffer.alloc(30);
  local.writeUInt32LE(0x04034b50, 0);
  local.writeUInt16LE(20, 4); // version needed
  local.writeUInt16LE(0x0800, 6); // flag: UTF-8 文件名
  local.writeUInt16LE(8, 8); // method: deflate
  local.writeUInt16LE(dosTime, 10);
  local.writeUInt16LE(dosDate, 12);
  local.writeUInt32LE(crc, 14);
  local.writeUInt32LE(csize.length, 18);
  local.writeUInt32LE(content.length, 22);
  local.writeUInt16LE(fname.length, 26);
  local.writeUInt16LE(0, 28); // extra len

  const central = Buffer.alloc(46);
  central.writeUInt32LE(0x02014b50, 0);
  central.writeUInt16LE(0x031e, 4); // made by: unix, 3.0
  central.writeUInt16LE(20, 6);
  central.writeUInt16LE(0x0800, 8);
  central.writeUInt16LE(8, 10);
  central.writeUInt16LE(dosTime, 12);
  central.writeUInt16LE(dosDate, 14);
  central.writeUInt32LE(crc, 16);
  central.writeUInt32LE(csize.length, 20);
  central.writeUInt32LE(content.length, 24);
  central.writeUInt16LE(fname.length, 28);
  central.writeUInt32LE((0o100755 << 16) >>> 0, 38); // external attr: 0755
  central.writeUInt32LE(0, 42); // offset of local header

  const centralSize = central.length + fname.length;
  const end = Buffer.alloc(22);
  end.writeUInt32LE(0x06054b50, 0);
  end.writeUInt16LE(1, 8);
  end.writeUInt16LE(1, 10);
  end.writeUInt32LE(centralSize, 12);
  end.writeUInt32LE(local.length + fname.length + csize.length, 16);

  return Buffer.concat([local, fname, csize, central, fname, end]);
}

// ── 打包 ─────────────────────────────────────────────────────────────────
const assets = [];
for (const [os, arch] of TARGETS) {
  const isWin = os === 'windows';
  const bin = isWin ? 'acp-agent.exe' : 'acp-agent';
  const src = path.join(DIST, `${os}-${arch}`, bin);
  const content = readFileSync(src);
  const mtime = Math.floor(statSync(src).mtimeMs / 1000);
  const out = path.join(DIST, `acp-agent_${TAG}_${os}_${arch}${isWin ? '.zip' : '.tar.gz'}`);
  writeFileSync(out, isWin ? zip(bin, content, mtime) : tarGz(bin, content, mtime));
  assets.push(out);
  console.log('%s <- %s（%d → %d 字节）', path.basename(out), src, content.length, statSync(out).size);
}

const lines = assets.map((f) => {
  const sum = createHash('sha256').update(readFileSync(f)).digest('hex');
  return `${sum}  ${path.basename(f)}`;
});
writeFileSync(path.join(DIST, 'SHA256SUMS'), lines.join('\n') + '\n');
console.log('\nSHA256SUMS：\n' + lines.join('\n'));
