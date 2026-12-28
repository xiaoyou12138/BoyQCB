"""打包 Boyqcb 发布包（Windows zip / Linux zip / Linux tar.gz）并写校验。

用法：
    python tools/package_release.py 1.3.3-rc.2-range.10

前置：
    - 仓库根目录已 `go build` 出 Windows 与 Linux 主程序，且已放进
      `output/releases/Boyqcb-v<ver>-windows-amd64/` 与 `-linux-amd64/`；
    - 各包目录里已有 `tools/`（ffmpeg/ffprobe 与许可）、`data/.htaccess`、
      `start.bat` / `start.sh` / `diag.sh` / `install-ffmpeg.sh`、`测试说明.md`。

脚本会：
    1. 按目录内容重算包内 `SHA256SUMS.txt`（不写自己）；
    2. 生成 zip（保留 Linux 可执行位）与 Linux tar.gz；
    3. 写压缩包旁的 `.sha256.txt`；
    4. 校验 zip/tar 可完整解压、包内校验和对得上、且不含运行期 rules.json/cache/logs。
"""

from __future__ import annotations

import hashlib
import pathlib
import stat
import sys
import tarfile
import tempfile
import zipfile

ROOT = pathlib.Path(__file__).resolve().parent.parent
RELEASES = ROOT / "output" / "releases"


def sha256(path: pathlib.Path) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(4 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def package_specs(version: str):
    win = f"Boyqcb-v{version}-windows-amd64"
    linux = f"Boyqcb-v{version}-linux-amd64"
    return [
        (win, {".exe"}, False),
        (linux, {"Boyqcb", "diag.sh", "install-ffmpeg.sh", "start.sh", "ffmpeg", "ffprobe"}, True),
    ]


def write_checksums(pkg_dir: pathlib.Path) -> list[str]:
    files = [
        p
        for p in pkg_dir.rglob("*")
        if p.is_file() and p.name != "SHA256SUMS.txt"
    ]
    files.sort(key=lambda p: p.relative_to(pkg_dir).as_posix())
    lines = [f"{sha256(p)}  {p.relative_to(pkg_dir).as_posix()}" for p in files]
    (pkg_dir / "SHA256SUMS.txt").write_text("\n".join(lines) + "\n", encoding="utf-8", newline="\n")
    return lines


def build_zip(pkg_dir: pathlib.Path, exec_names: set[str], out: pathlib.Path) -> None:
    items = [pkg_dir] + sorted(pkg_dir.rglob("*"))
    with zipfile.ZipFile(out, "w", compression=zipfile.ZIP_DEFLATED, compresslevel=6) as zf:
        for p in items:
            rel = p.relative_to(pkg_dir).as_posix()
            arc = pkg_dir.name + "/" if p == pkg_dir else f"{pkg_dir.name}/{rel}" + ("/" if p.is_dir() else "")
            mode = 0o755 if (p.is_dir() or p.name in exec_names) else 0o644
            zi = zipfile.ZipInfo(arc, date_time=(2026, 1, 1, 0, 0, 0))
            zi.create_system = 3
            zi.external_attr = ((stat.S_IFDIR | mode) if p.is_dir() else (stat.S_IFREG | mode)) << 16
            zi.compress_type = zipfile.ZIP_DEFLATED
            zi._compresslevel = 6
            if p.is_dir():
                zf.writestr(zi, b"")
            else:
                with open(p, "rb") as src, zf.open(zi, "w", force_zip64=True) as dst:
                    for chunk in iter(lambda: src.read(4 << 20), b""):
                        dst.write(chunk)


def build_tar(pkg_dir: pathlib.Path, exec_names: set[str], out: pathlib.Path) -> None:
    items = [pkg_dir] + sorted(pkg_dir.rglob("*"))
    with tarfile.open(out, "w:gz", compresslevel=6) as tf:
        for p in items:
            rel = p.relative_to(pkg_dir).as_posix()
            arc = pkg_dir.name if p == pkg_dir else f"{pkg_dir.name}/{rel}"
            ti = tf.gettarinfo(str(p), arcname=arc)
            ti.mode = 0o755 if (p.is_dir() or p.name in exec_names) else 0o644
            ti.uid = ti.gid = 0
            ti.uname = ti.gname = ""
            ti.mtime = 1767225600
            if p.is_dir():
                tf.addfile(ti)
            else:
                with open(p, "rb") as src:
                    tf.addfile(ti, src)


def verify(archive: pathlib.Path) -> None:
    work = pathlib.Path(tempfile.mkdtemp(prefix="qcb-verify-"))
    try:
        target = work / archive.name
        target.mkdir()
        if archive.suffix == ".zip":
            with zipfile.ZipFile(archive) as z:
                assert z.testzip() is None, "zip 损坏"
                z.extractall(target)
        else:
            with tarfile.open(archive, "r:gz") as t:
                for m in t.getmembers():
                    assert not (m.issym() or m.islnk()), f"不允许链接: {m.name}"
                    assert not m.name.startswith("/"), f"绝对路径: {m.name}"
                    assert ".." not in pathlib.PurePosixPath(m.name).parts, f"越界路径: {m.name}"
                t.extractall(target, filter="data")
        top = next(target.iterdir())
        for line in (top / "SHA256SUMS.txt").read_text(encoding="utf-8").splitlines():
            digest, rel = line.split("  ", 1)
            assert sha256(top / rel) == digest, f"校验不符: {rel}"
        for bad in ("data/rules.json", "cache", "logs"):
            assert not (top / bad).exists(), f"包内不应含运行期产物: {bad}"
    finally:
        import shutil

        shutil.rmtree(work, ignore_errors=True)


def main() -> int:
    if len(sys.argv) != 2:
        print(__doc__)
        return 2
    version = sys.argv[1]
    results = []
    for name, exec_names, is_linux in package_specs(version):
        pkg_dir = RELEASES / name
        if not pkg_dir.is_dir():
            print(f"缺少目录: {pkg_dir}")
            return 1
        write_checksums(pkg_dir)
        zip_path = RELEASES / f"{name}.zip"
        build_zip(pkg_dir, exec_names, zip_path)
        verify(zip_path)
        results.append(zip_path)
        if is_linux:
            tar_path = RELEASES / f"{name}.tar.gz"
            build_tar(pkg_dir, exec_names, tar_path)
            verify(tar_path)
            results.append(tar_path)
    for archive in results:
        digest = sha256(archive)
        side = archive.with_name(archive.name + ".sha256.txt")
        side.write_text(f"{digest}  {archive.name}\n", encoding="utf-8", newline="\n")
        print(f"{archive.name}\t{archive.stat().st_size}\t{digest}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
