"""Check Wego from a clean downstream module, without a workspace or replaces."""

import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import zipfile

ROOT = Path(__file__).resolve().parents[2]
WEGO = "github.com/Jinchenyuan/wego"
CANDIDATE = "v0.0.0-ci"


def output(*args, cwd=ROOT, env=None):
    result = subprocess.run(args, cwd=cwd, env=env, text=True, stdout=subprocess.PIPE)
    if result.returncode:
        raise SystemExit(f"{' '.join(args)} failed\n{result.stdout}")
    return result.stdout.strip()


def read_modules(files):
    # A nested go.mod is always a packaging boundary, including benchmark fixtures.
    boundaries = {p.parent for p in files if p.name == "go.mod"}
    modules = {}
    for directory in sorted(boundaries):
        if directory.parts[:1] == ("benchmarks",):
            continue
        spec = json.loads(output("go", "mod", "edit", "-json", cwd=ROOT / directory))
        name = (Path(WEGO) / directory).as_posix()
        if spec["Module"]["Path"] != name:
            raise SystemExit(f"{directory}/go.mod: expected module {name}")
        modules[name] = (directory, spec)

    versions = {WEGO: CANDIDATE}
    for dep in modules[WEGO][1]["Require"]:
        if dep["Path"].startswith(WEGO + "/"):
            versions[dep["Path"]] = dep["Version"]
    if versions.keys() != modules.keys():
        raise SystemExit(f"Root requirements and modules differ: {versions.keys() ^ modules.keys()}")
    for directory, spec in modules.values():
        for dep in spec.get("Require") or []:
            name = dep["Path"]
            if name.startswith(WEGO + "/") and versions.get(name) != dep["Version"]:
                raise SystemExit(f"{directory}/go.mod: {name}@{dep['Version']} differs from root")
        for rule in spec.get("Replace") or []:
            name = rule["Old"]["Path"]
            replacement = (ROOT / directory / rule["New"]["Path"]).resolve()
            if name in modules and replacement != ROOT / modules[name][0]:
                raise SystemExit(f"{directory}/go.mod: wrong local replacement for {name}")
    return versions, boundaries


def package(proxy, name, version, files, boundaries):
    directory = Path(name).relative_to(WEGO)
    # Go escapes uppercase characters in proxy URLs, but not inside zip entries.
    escaped = re.sub("[A-Z]", lambda m: "!" + m[0].lower(), name + "/@v/" + version)
    prefix = proxy / escaped
    prefix.parent.mkdir(parents=True, exist_ok=True)
    Path(f"{prefix}.info").write_text(json.dumps({"Version": version, "Time": "2026-01-01T00:00:00Z"}))
    Path(f"{prefix}.mod").write_bytes((ROOT / directory / "go.mod").read_bytes())
    with zipfile.ZipFile(f"{prefix}.zip", "w", zipfile.ZIP_DEFLATED) as archive:
        for path in files:
            if "vendor" in path.parts or not path.is_relative_to(directory):
                continue
            owner = next(parent for parent in path.parents if parent in boundaries)
            if owner == directory and not (ROOT / path).is_symlink():
                archive.write(ROOT / path, f"{name}@{version}/{path.relative_to(directory)}")


def check_quick_start(consumer, env):
    # Run the documented source so stale imports and example output fail CI.
    readme = (ROOT / "readme.md").read_text(encoding="utf-8")
    section = readme.partition("\n## Quick start\n")[2].partition("\n## ")[0]
    example = re.search(r"^```go\n(.*?)^```$", section, re.MULTILINE | re.DOTALL)
    if not example:
        raise SystemExit("Missing Go example in README Quick start")
    app = consumer / "orders"
    app.mkdir()
    (app / "main.go").write_text(example[1], encoding="utf-8")
    actual = output("go", "run", "-mod=mod", "./orders", cwd=consumer, env=env)
    if actual != "accepted":
        raise SystemExit(f"README Quick start returned {actual!r}, expected 'accepted'")
    print("README Quick start:", actual, flush=True)


def check(work, versions, local, files, boundaries):
    consumer = work / "consumer"
    consumer.mkdir()
    # Resolve a toolchain selected by GOTOOLCHAIN before isolating its cache.
    go_bin = Path(output("go", "env", "GOROOT")) / "bin"
    env = dict(os.environ, GOMODCACHE=str(work / "cache"), GOFLAGS="-modcacherw",
               PATH=str(go_bin) + os.pathsep + os.environ["PATH"], GOTOOLCHAIN="local")
    target = next(iter(versions))
    (consumer / "go.mod").write_text(
        f"module example.org/consumer\n\ngo 1.26.0\n\nrequire {target} {versions[target]}\n"
    )

    # Only the ephemeral archives bypass the public checksum database. Never
    # serve a checkout under a released version in the developer's module cache.
    proxy = work / "proxy"
    offline = dict(env, GOPROXY=proxy.as_uri(), GONOPROXY="none", GONOSUMDB=WEGO)
    sums = []
    for name in local:
        version = versions[name]
        package(proxy, name, version, files, boundaries)
        data = json.loads(output("go", "mod", "download", "-json", f"{name}@{version}",
                                 cwd=consumer, env=offline))
        sums.append(f"{name} {version} {data['Sum']}\n")
        sums.append(f"{name} {version}/go.mod {data['GoModSum']}\n")
    (consumer / "go.sum").write_text("".join(sums))

    def go(*args):
        print("go", *args, flush=True)
        subprocess.run(["go", *args], cwd=consumer, env=env, check=True)

    if target == WEGO:
        check_quick_start(consumer, env)
        go("build", "-mod=mod", *versions, WEGO + "/integration/...")
        go("run", "-mod=mod", WEGO + "/examples/messaging")
        go("run", "-mod=mod", WEGO + "/examples/scheduler", "memory")
        (consumer / "contract.go").write_text(
            'package consumer\nimport "context"\ntype Echo interface { Ping(context.Context) error }\n'
        )
        go("run", "-mod=mod", WEGO + "/rpc/cmd/wego-gen", "-type", "Echo",
           "-service", "echo", "-transport", "wego")
        (consumer / "client.go").write_text("package consumer\nvar _ = NewEchoRPC\n")
        go("build", "-mod=mod", ".")
    else:
        go("build", "-mod=mod", target, target + "/...")

    go("mod", "verify")
    selected = output("go", "list", "-m", "-f", "{{.Path}} {{.Version}}{{if .Replace}} replaced{{end}}",
                      *versions, cwd=consumer, env=env)
    print(selected)
    if set(selected.splitlines()) != {f"{k} {v}" for k, v in versions.items()}:
        raise SystemExit("Consumer selected unexpected versions or replacements")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--published", action="store_true", help="use released dependencies of the root")
    mode.add_argument("--tag", help="download and compile an actual release tag")
    args = parser.parse_args()
    os.environ["GOWORK"] = "off"
    files = [Path(p) for p in output("git", "ls-files", "-z").split("\0") if p]
    versions, boundaries = read_modules(files)
    local = [WEGO] if args.published else list(versions)
    if args.tag is not None:
        directory, _, version = args.tag.rpartition("/")
        name = WEGO + ("/" + directory if directory else "")
        if name not in versions or not re.fullmatch(r"v\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?", version):
            parser.error(f"unknown module or invalid release tag: {args.tag}")
        if name == WEGO:
            versions[WEGO] = version
        else:
            if version != versions[name]:
                parser.error(f"{name} is pinned to {versions[name]}, got {version}")
            versions = {name: version}
        local = []
    with tempfile.TemporaryDirectory() as work:
        check(Path(work), versions, local, files, boundaries)


if __name__ == "__main__":
    main()
