"""Build, smoke-test and zip a native Fusion binary."""
from hashlib import sha256
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import zipfile

root = Path(__file__).resolve().parents[1]
os.chdir(root)
version = sys.argv[1] if len(sys.argv) > 1 else "dev"
if not re.fullmatch(r"[A-Za-z0-9.+_-]{1,80}", version):
    raise ValueError("Invalid version")
system, arch = subprocess.check_output(["go", "env", "GOOS", "GOARCH"], text=True).split()
exe = "fusion.exe" if system == "windows" else "fusion"
dist = root / "dist"
dist.mkdir(exist_ok=True)
name = f"fusion-{version}-{system}-{arch}.zip"
with tempfile.TemporaryDirectory() as temp:
    binary = Path(temp) / exe
    flags = f"-s -w -X github.com/sundaram2021/fusionDB/cmd.version={version}"
    if system == "linux":
        flags += " -linkmode external -extldflags -static"
    subprocess.run(["go", "build", "-trimpath", "-buildvcs=false", "-tags",
                    "sqlite_omit_load_extension,netgo,osusergo", "-ldflags", flags,
                    "-o", binary, "."], env=dict(os.environ, CGO_ENABLED="1"), check=True)
    actual = subprocess.check_output([binary, "--version"], text=True).strip()
    if actual != f"fusion version {version}":
        raise RuntimeError(actual)
    subprocess.run([binary, "demo"], check=True)
    with zipfile.ZipFile(dist / name, "w", compression=zipfile.ZIP_DEFLATED) as archive:
        archive.write(binary, exe)
        files = [Path("LICENSE"), Path("docs/fusion.gif"), Path("bench/README.md")]
        for glob in ("*.md", "examples/*.yaml", "bench/results/*", "bench/*.py", "cmdControllers/*/*.yaml", "docs/*.md"):
            files.extend(sorted(root.glob(glob)))
        for file in files:
            file = file.resolve().relative_to(root)
            archive.write(file)
digest = sha256((dist / name).read_bytes()).hexdigest()
(dist / (name + ".sha256")).write_text(f"{digest}  {name}\n", encoding="ascii")
print(name, digest)
