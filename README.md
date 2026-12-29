# glean with model selection

A build of the [Glean CLI](https://github.com/gleanwork/glean-cli) (MIT license) that lets you choose the model and reasoning effort, and keeps that choice for every chat until you change it.

## Install

1. Open **Releases** in this repository and download `glean.exe` from the latest build (`glean-arm64.exe` for ARM PCs).
2. Replace your current `glean.exe` with it, in the same folder that's already on your PATH.
3. Run `glean auth login` once. It now also asks for permission to list models, when your Glean server supports it.

## Use

| Where | Command | What it does |
|---|---|---|
| PowerShell | `glean model` | Numbered picker for model and effort; saved for every chat |
| PowerShell | `glean model 3 high` / `glean model auto` | Set directly / let Glean pick |
| PowerShell | `glean models` | List models and the efforts each accepts |
| PowerShell | `glean chat "question"` | Uses the saved model |
| PowerShell | `glean chat --model <ID> --effort low "q"` | Override for one message |
| Full-screen chat (`glean`) | `/model` | List models and show the current one |
| Full-screen chat | `/model 2 high`, `/model effort max`, `/model auto` | Change it; also saved for future chats |

The choice is stored in `%USERPROFILE%\.glean\model.json`. The `GLEAN_MODEL` and `GLEAN_EFFORT` environment variables override it.

## Notes

- Model listing and model selection use beta Glean Platform APIs. Glean treats the model as requested, not guaranteed.
- With **Auto**, chats run exactly as in the stock CLI, including `/mode`.
- `glean update` is turned off so it can't replace this build with the stock release. New builds appear under Releases.

## How it's built

`.github/workflows/build.yml` checks out `gleanwork/glean-cli` at a pinned commit, copies in `overlay/`, makes the small anchored edits in `scripts/apply_fork.py`, runs the upstream test suite plus this fork's tests, builds the Windows executables, and publishes a release. Each run writes its results to `STATUS.md` on the [`build-status`](../../tree/build-status) branch.
