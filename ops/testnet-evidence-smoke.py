import json
import os
import pathlib
import secrets
import shutil
import subprocess
import tempfile
import time


ROOT = pathlib.Path(__file__).resolve().parents[1]
PROJECT = "momentum-evidence-check-" + secrets.token_hex(4)
ENV = {key: value for key, value in os.environ.items()
       if key in {"HOME", "PATH", "TMPDIR", "DOCKER_HOST", "DOCKER_CONTEXT"}}
ENV.update(MOMENTUM_POSTGRES_PASSWORD=secrets.token_hex(16), GOTOOLCHAIN="local")


def run(args, seconds=30, extra=None, check=True):
    """Запускает ограниченную по времени команду с очищенным окружением."""
    result = subprocess.run(args, cwd=ROOT, env={**ENV, **(extra or {})},
                            text=True, capture_output=True, timeout=seconds)
    if check and result.returncode:
        raise RuntimeError(f"{args[:3]} завершилась с {result.returncode}: {result.stderr[-500:]}")
    return result


def main():
    """Готовит синтетический архив и проверяет Compose Unix socket."""
    with tempfile.TemporaryDirectory(prefix="momentum-evidence-smoke-") as tmp:
        folder = pathlib.Path(tmp)
        folder.chmod(0o755)
        probe_source = ROOT / "ops/testdata/testnet_evidence_probe.go"
        probe_source_copy = folder / "probe.go"
        shutil.copyfile(probe_source, probe_source_copy)
        shutil.copyfile(ROOT / "configs/momentum.testnet.example.yaml", folder / "config.yaml")
        keys = json.loads(run(["go", "run", str(probe_source_copy), "prepare", tmp], 90).stdout)
        run(["go", "build", "-o", str(folder / "probe"), str(probe_source_copy)], 90,
            {"GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "0"})
        ENV.update(MOMENTUM_TESTNET_INPUT_DIR=tmp, MOMENTUM_TESTNET_EVIDENCE_ARCHIVE_DIR=tmp)
        override = folder / "offline.yml"
        override.write_text(
            f"services:\n  testnet:\n    image: {PROJECT}:local\n"
            f"  testnet-evidence:\n    image: {PROJECT}:local\n"
            "networks:\n  momentum-egress:\n    internal: true\n"
        )
        compose = ["docker", "compose", "-p", PROJECT, "-f",
                   str(ROOT / "ops/docker-compose.momentum.yml"), "-f", str(override),
                   "--profile", "testnet", "--profile", "testnet-evidence"]
        registry = PROJECT + "-registry"
        try:
            resolved = json.loads(run(compose + ["config", "--format", "json"]).stdout)
            services = resolved["services"]
            mounts = {name: {mount["target"]: mount for mount in service.get("volumes", [])}
                      for name, service in services.items()}
            socket_path = "/run/momentum-evidence"
            socket_mounts = [mounts[name].get(socket_path, {})
                             for name in ("testnet", "testnet-evidence")]
            if (services["testnet"].get("network_mode") != "service:postgres"
                    or services["testnet-evidence"].get("network_mode") != "none"
                    or not resolved["networks"]["momentum-egress"].get("internal")
                    or any(service.get("ports") for service in services.values())
                    or len(socket_mounts) != 2 or socket_mounts[0].get("source") != socket_mounts[1].get("source")
                    or socket_mounts[0].get("source") != "momentum-evidence"
                    or socket_mounts[0].get("read_only") is not True
                    or socket_mounts[1].get("read_only", False)):
                raise RuntimeError("resolved Compose network or socket-volume policy is unsafe")
            run(compose + ["pull", "postgres"], 180)
            run(compose + ["build", "testnet"], 360)
            run(compose + ["up", "--pull", "never", "--wait", "-d", "postgres"], 90)
            run(compose + ["run", "--pull", "never", "--no-deps", "--rm", "-d",
                           "--name", registry, "-e", "MOMENTUM_TESTNET_EVIDENCE_ARCHIVE_PUBLIC_KEY",
                           "-e", "MOMENTUM_TESTNET_EVIDENCE_SIGNER_SEED", "testnet-evidence",
                           "testnet", "evidence-serve", "-socket",
                           "/run/momentum-evidence/evidence.sock", "-archive",
                           "/run/momentum-archive/evidence.json", "-max-age", "20m"], 45, keys)
            for _ in range(15):
                result = run(compose + ["run", "--pull", "never", "--no-deps", "--rm", "-T",
                                        "-e", "MOMENTUM_TESTNET_EVIDENCE_PUBLIC_KEY", "--entrypoint",
                                        "/run/momentum-testnet/probe", "testnet", "probe"],
                             25, keys, check=False)
                if result.returncode == 0:
                    print(result.stdout.strip())
                    return
                time.sleep(1)
            raise RuntimeError(f"probe did not receive a valid signed response: {result.stderr[-500:]}")
        finally:
            run(["docker", "rm", "-f", registry], 20, check=False)
            run(compose + ["down", "--volumes", "--remove-orphans"], 30, check=False)


if __name__ == "__main__":
    main()
