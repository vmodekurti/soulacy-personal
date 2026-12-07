# Product identity

This file is the single source of truth for how Soulacy describes itself. The
README, the docs home, the website hero, and the default navigation must agree
with it. If a surface disagrees, fix the surface, not this file, unless the
product direction has actually changed.

## Positioning (Track A)

> **Your private AI assistant on your own hardware, where nothing risky happens
> without your approval or a line of YAML you can read.**

Short form for titles and meta descriptions:

> Your private AI assistant, on hardware you own. Nothing risky without your
> approval.

## The three claims we make, and the proof for each

| Claim | Where the proof lives |
|-------|-----------------------|
| Nothing risky happens without approval | Approval gates and fail-closed defaults in the runtime; [security model](security/index.md) |
| Behavior is a readable file | `SOUL.yaml` per agent; `sy agent validate`; [SOUL reference](agents/soul-yaml.md) |
| It runs on hardware you own | Single binary, local models supported; [Personal setup](personal.md) |

If a claim has no proof in that table, do not put it on a public surface.

## What we do not claim

- Zero setup. Install is a terminal command and roughly ten minutes. There is
  no hosted signup for Personal.
- Enterprise or production-hardened isolation. Ordinary Python tools still use
  advisory limits on macOS, and plugin tools do not yet honor Docker execution.
  See [sandbox](security/sandbox.md).
- v1.0 status. The product is pre-1.0. Say `v0.1.x` or "pre-1.0", not "stable".

## Where the iPhone fits

The iPhone app (Genie) is an **optional companion**, not the headline. It is
the best way to approve actions away from a desk and to receive scheduled work.
Public copy mentions it after the core promise, never as the first sentence.

## Navigation rule

The sidebar shows three levels (see `gui/src/lib/nav.js`):

- **Simple**: the daily surfaces. Feed, Agent Builder, Missions, Dashboard,
  Deployed, Templates, About You, Settings.
- **Standard**: everyday tools added on top: Chat, Studio, Learning, Knowledge,
  Delivery, Automations, Connectors, Skills, Providers, Runs, and similar.
- **Advanced**: developer and operator surfaces: Autopilot, Queues, Workboard,
  MCP, Plugins, Secrets, Reports, Browser, Mobile, Logs.

A new page must be given a level in `nav.js`. A page that duplicates another
concept should be merged into it or moved to Advanced, not added as a new
top-level destination.

## Overlaps resolved by this decision

| Overlap | Decision |
|---------|----------|
| Missions vs Autopilot vs Workboard | Missions is the Simple entry point for "something that runs for me". Autopilot and Workboard stay Advanced. |
| Genie vs Chat | Chat is the web surface. Genie is the iPhone companion. They are not two sidebar items. |
| Studio vs Flow | Studio is the build surface. Flow is a deep-link editor, not in the sidebar. |
| Memory vs About You vs Knowledge | About You is the structured person model (Simple). Learning and Knowledge are Standard. |

## Changing this file

Change it only when the wedge changes. Track B (developer runtime) would
de-emphasize the iPhone and prioritize SDKs and OTLP. That is a product
decision and needs a written reason here before any surface is rewritten.
