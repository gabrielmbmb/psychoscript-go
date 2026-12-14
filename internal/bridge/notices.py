"""Run from internal/bridge after updating Cargo.lock or Go dependencies."""
from collections import defaultdict
import json
from pathlib import Path
from subprocess import check_output


def run(*args):
    return check_output(args, text=True).strip()


texts = defaultdict(list)


def notice(package, path):
    texts[path.read_text().strip()].append(package)


packages = json.loads(run("cargo", "metadata", "--locked", "--format-version", "1",
                          "--filter-platform", "wasm32-wasip1"))["packages"]
for p in packages:
    if p["name"] == "ps_bridge":
        continue
    root = Path(p["manifest_path"]).parent
    files = sorted(root.glob("LICENSE*"))
    if p["name"].startswith("oxc_"):
        # Oxc's crates share the workspace license (crates_v0.159.0).
        files = [Path("LICENSE.oxc")]
    if not files:
        raise ValueError(p["name"])
    for f in files:
        notice(f'{p["name"]} {p["version"]} ({p["license"]})', f)

rust = Path(run("rustc", "--print", "sysroot")) / "share/doc/rust/licenses"
for name in ("Apache-2.0", "MIT", "LLVM-exception"):
    notice("Rust 1.99.1 standard library / compiler runtime", rust / (name + ".txt"))

notice("Go standard library", Path(run("go", "env", "GOROOT")) / "LICENSE")
for module in ("github.com/tetratelabs/wazero", "golang.org/x/sys"):
    m = json.loads(run("go", "list", "-m", "-json", module))
    for name in ("LICENSE", "NOTICE"):
        path = Path(m["Dir"]) / name
        if path.exists():
            notice(module + " " + m["Version"], path)

with Path("../wasm/THIRD_PARTY_NOTICES.txt").open("w") as out:
    print("Third-party licenses (including build dependencies and alternate license choices).", file=out)
    print("Rust library attribution: https://doc.rust-lang.org/1.99.1/COPYRIGHT-library.html", file=out)
    for body, packages in texts.items():
        print("\n" + "=" * 78, "\n".join(packages), "", body, sep="\n", file=out)
