import os, pathlib, sys
skill_root = pathlib.Path(os.environ.get("MORA_HONE_SKILL_PATH") or os.environ["DRONA_HONE_SKILL_PATH"])
text = (skill_root / "SKILL.md").read_text(encoding="utf-8")
print("status=pass" if "bad" not in text else "status=fail")
sys.exit(1 if "bad" in text else 0)
