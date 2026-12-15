#!/usr/bin/env python3
"""Remote-side test file generator for transfer_testenv (runs ON the target server).

Deterministic, seeded generation so every deployment produces byte-identical files
and a manifest whose md5/size values can be trusted by the smoke tester.

Size classes are chosen to exercise this tool's known decision boundaries:
  - small (<10 MiB):        full-content MD5 validation path (fileSizeLimit)
  - fileSizeLimit exact:    boundary of the head+tail shortcut
  - >limit "twin pair":     two files sharing identical first/last 2 KiB but differing
                            in the middle — regression bait for head+tail-only checksums
"""

import argparse
import hashlib
import json
import os
import random
import sys
import time

CHUNK = 1 << 20  # 1 MiB write chunks


def _randbytes(rng, n):
    """Deterministic random bytes; randbytes() needs py>=3.9, fallback keeps old interpreters correct."""
    if hasattr(rng, "randbytes"):
        return rng.randbytes(n)
    return bytes(bytearray(rng.getrandbits(8) for _ in range(n)))


def parse_size(text):
    """Accept plain bytes or suffixed sizes: B / K(KB) / M(MB) / G(GB), e.g. '512', '8K', '9MB'."""
    t = str(text).strip().upper()
    for suffix, mult in (("GB", 1 << 30), ("G", 1 << 30),
                         ("MB", 1 << 20), ("M", 1 << 20),
                         ("KB", 1 << 10), ("K", 1 << 10),
                         ("B", 1)):
        if t.endswith(suffix):
            return int(float(t[: -len(suffix)].strip()) * mult)
    return int(float(t))


def gen_random(root, rel, size, seed):
    """Deterministic pseudo-random content streamed in chunks."""
    rng = random.Random(seed + size)  # same (name-independent) stream per size+seed is fine:
    md5 = hashlib.md5()
    written = 0
    with open(os.path.join(root, rel), "wb") as f:
        while written < size:
            n = min(CHUNK, size - written)
            buf = _randbytes(rng, n)
            f.write(buf)
            md5.update(buf)
            written += n
    return md5.hexdigest()


def gen_twin_pair(root, rel_a, rel_b, size, seed):
    """Two files with identical head/tail (2 KiB each) but different middles."""
    probe = 2048
    assert size > probe * 2 + 16, "twin pair needs size > 4KiB+16"
    rng = random.Random(seed ^ 0x5EED)
    head = _randbytes(rng, probe)
    tail = _randbytes(rng, probe)

    digests = {}
    mid_target = size - probe * 2  # 中段应写入的总字节数（相对量，杜绝绝对偏移误算导致的死循环）
    for tag, rel in (("a", rel_a), ("b", rel_b)):
        mid_seed = seed + (0xA1 if tag == "a" else 0xB2)
        rng_mid = random.Random(mid_seed)
        md5 = hashlib.md5()
        md5.update(head)
        with open(os.path.join(root, rel), "wb") as f:
            f.write(head)
            w_done = 0
            while w_done < mid_target:
                n = min(CHUNK, mid_target - w_done)
                buf = _randbytes(rng_mid, n)
                f.write(buf)
                md5.update(buf)
                w_done += n
            assert w_done == mid_target, "twin middle section length mismatch"
            f.write(tail)
            md5.update(tail)
        if os.path.getsize(os.path.join(root, rel)) != size:
            raise AssertionError(f"{rel}: final twin length {os.path.getsize(os.path.join(root, rel))} != {size}")
        digests[rel] = md5.hexdigest()

    # sanity: heads/tails identical, content differs (guards against generator regressions)
    ha = open(os.path.join(root, rel_a), "rb").read(probe)
    hb = open(os.path.join(root, rel_b), "rb").read(probe)
    assert ha == hb and digests[rel_a] != digests[rel_b], "twin pair invariant violated"
    return digests


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--root", required=True, help="files root directory on the server")
    ap.add_argument("--seed", type=int, default=20261215)
    ap.add_argument("--size", action="append", default=None,
                    help='explicit sizes like "9M" or "64M"; repeatable. Default: 1B,8K,9M')
    ap.add_argument("--twins-size", type=int, default=parse_size("10M") + 8192,
                    help="size for the head/tail-identical twin pair (default: fileSizeLimit+8KiB)")
    ap.add_argument("--force", action="store_true", help="regenerate even if file exists with right size")
    args = ap.parse_args()

    sizes = [parse_size(s) for s in (args.size or ["1B", "8K", "9M"])]
    os.makedirs(args.root, exist_ok=True)

    manifest = {"generated_at": time.strftime("%Y-%m-%dT%H:%M:%S%z"), "seed": args.seed,
                "sizes_spec": sorted(sizes), "files": []}

    for size in sizes:
        rel = f"rand_{size}.bin" if size else "empty.bin"
        path = os.path.join(args.root, rel)
        # 幂等复用：仅当文件已存在且尺寸精确匹配才复用（半成品必须重新生成）；--force强制重造
        reusable = (not args.force and os.path.exists(path) and os.path.getsize(path) == size)
        if reusable:
            h = hashlib.md5()
            with open(path, "rb") as f:
                for chunk in iter(lambda: f.read(CHUNK), b""):
                    h.update(chunk)
            md5 = h.hexdigest()
        else:
            md5 = gen_random(args.root, rel, size, args.seed)
        manifest["files"].append({"rel": rel, "size": size, "md5": md5})

    # twin pair exercises >fileSizeLimit head+tail checksum semantics (see module docstring)
    a_rel, b_rel = f"twin_a_{args.twins_size}.bin", f"twin_b_{args.twins_size}.bin"
    twins_reusable = all(
        not args.force and os.path.exists(os.path.join(args.root, r))
        and os.path.getsize(os.path.join(args.root, r)) == args.twins_size
        for r in (a_rel, b_rel))
    if twins_reusable:  # 复用已有孪生对：从盘上重算md5入manifest，不重写内容
        twins = {}
        for rel in (a_rel, b_rel):
            h = hashlib.md5()
            with open(os.path.join(args.root, rel), "rb") as f:
                for chunk in iter(lambda: f.read(CHUNK), b""):
                    h.update(chunk)
            twins[rel] = h.hexdigest()
    else:
        twins = gen_twin_pair(args.root, a_rel, b_rel, args.twins_size, args.seed)
    for rel in (a_rel, b_rel):
        manifest["files"].append({"rel": rel, "size": args.twins_size, "md5": twins[rel]})

    with open(os.path.join(args.root, "manifest.json"), "w") as f:
        json.dump(manifest, f, indent=2)

    print(f"generated {len(manifest['files'])} files under {args.root}")
    for e in manifest["files"]:
        print(f"  {e['rel']:>24}  {e['size']:>12} B  md5={e['md5']}")


if __name__ == "__main__":
    sys.exit(main())
