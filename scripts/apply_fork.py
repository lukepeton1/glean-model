#!/usr/bin/env python3
"""Apply the model-selection fork to a glean-cli checkout.

Usage: apply_fork.py <upstream checkout> <overlay dir>

Copies the overlay's new files in, then makes small anchored edits to
upstream files. Each anchor must appear exactly once, so an upstream change
fails loudly instead of being patched in the wrong place.
"""
import pathlib
import shutil
import sys

up = pathlib.Path(sys.argv[1])
overlay = pathlib.Path(sys.argv[2])

for src in sorted(overlay.rglob("*")):
    if src.is_file():
        dest = up / src.relative_to(overlay)
        dest.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(src, dest)
        print(f"added   {dest.relative_to(up)}")

# (file, anchor, replacement, required)
EDITS = [
    ("cmd/root.go", "NewCmdChat(),",
     "withModelSelection(NewCmdChat()),\n\t\tNewCmdModels(),\n\t\tNewCmdModel(),", True),
    ("cmd/root.go", "cmd.AddCommand(NewCmdUpdate())",
     "cmd.AddCommand(newForkUpdateCmd())", True),
    ("internal/auth/auth.go", "func resolveScopes(provider *oidc.Provider) []string {",
     "func resolveBaseScopes(provider *oidc.Provider) []string {", True),
    ("internal/tui/model.go", "func (m *Model) callAPI() tea.Cmd {",
     "func (m *Model) callAPI() tea.Cmd {\n\tif cmd := m.platformCallAPI(); cmd != nil {\n\t\treturn cmd\n\t}", True),
    ("internal/tui/commands.go", "case \"help\":",
     "case \"model\":\n\t\treturn m.handleModelSlash(args)\n\tcase \"help\":", True),
    ("internal/tui/commands.go", "{\"/help\", \"Show keyboard shortcuts\"},",
     "{\"/model\", \"Choose the model and reasoning effort (kept for future chats)\"},\n\t{\"/help\", \"Show keyboard shortcuts\"},", True),
    ("internal/tui/commands.go", "try: /clear, /mode, /help",
     "try: /clear, /mode, /model, /help", False),
]

failed = False
for rel, anchor, replacement, required in EDITS:
    path = up / rel
    text = path.read_text(encoding="utf-8")
    if replacement in text:
        print(f"skip    {rel}: already applied")
        continue
    count = text.count(anchor)
    if count != 1:
        level = "ERROR" if required else "warn"
        print(f"{level}   {rel}: expected 1 match for {anchor!r}, found {count}")
        failed = failed or required
        continue
    path.write_text(text.replace(anchor, replacement), encoding="utf-8")
    print(f"edited  {rel}")

sys.exit(1 if failed else 0)
