"""Runs the North Star API on this machine."""

from __future__ import annotations

import argparse
import os
from datetime import date
from pathlib import Path

from backend.app import create_app
from backend.sample import write_sample
from backend.utils.data_dir import data_dir


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--port", type=int, default=7720)
    parser.add_argument("--sample", action="store_true", help="use invented data in ~/.agents/northstar-sample")
    args = parser.parse_args()
    if args.sample:
        directory = Path.home() / ".agents" / "northstar-sample"
        write_sample(directory, date.today())
        os.environ["NORTHSTAR_DATA_DIR"] = str(directory)
    missing = [name for name in ("financialData.json", "cashflowData.json") if not (data_dir() / name).exists()]
    if missing:
        raise SystemExit(f"{data_dir()} has no {' and no '.join(missing)}. Set NORTHSTAR_DATA_DIR, or try it with --sample.")
    print(f"Data: {data_dir()}", flush=True)
    if data_dir().stat().st_mode & 0o077:
        print(f"Other users of this machine can open this folder. To stop that: chmod 700 {data_dir()}", flush=True)
    create_app().run(host="127.0.0.1", port=args.port)


if __name__ == "__main__":
    main()
