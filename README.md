# Soulacy

<img src="docs/assets/living-core-blue-v1.png" width="64" height="64" alt="Soulacy Blue Living Core logo" />

**Your private AI assistant on your own hardware, where nothing risky happens
without your approval or a line of YAML you can read.**

Soulacy Personal is a complete self-hosted agent system: one binary, agents as
readable YAML, a web workspace, schedules, chat channels, adaptive memory, and
support for local or cloud models. It runs on a laptop, home server, Raspberry
Pi, or small VPS. The positioning and its proof points are locked in
[docs/PRODUCT_IDENTITY.md](docs/PRODUCT_IDENTITY.md).

Every agent is a `SOUL.yaml` file you can read, diff, and validate with
`sy agent validate`. A privileged action waits for a recorded approval or an
explicit policy you can inspect.

The iPhone app, Genie, is an optional companion. It is the best way to approve
actions away from your desk and to receive scheduled work. The web workspace
does the same job on the machine.

WhatsApp, Telegram, Slack, Discord, email, HTTP, and custom adapters are first
class channels too.
An agent can receive a request, reply, or deliver scheduled work through any
configured channel, with the same permissions, memory, and run history.

**Every privileged action has an answer.** It either waits for a recorded
approval or follows explicit agent and gateway policy you can inspect. A
scheduled run cannot approve itself, and text fetched from a website or MCP
server cannot grant itself more authority.

```bash
curl -fsSL https://soulacy.io/install.sh | bash
```

Then it gets personal. Soulacy keeps a structured picture of how your days
actually go: your routine, the people who matter, what you owe and when, and
how you want to be helped. It learns by asking in the browser. Pair the iPhone
app and enable a sense when you want it to keep up with calendar, Focus,
location, or health signals. Every sense is off until you allow it.

**Honest about setup:** there is no hosted version to sign up for. You need a
machine you can run a server on and about ten minutes in a terminal. That is
also the reason nobody else holds your data.

## Start with a useful, checkable task

- [First successful run](https://docs.soulacy.io/getting-started/quickstart/):
  connect one model, summarize supplied notes, and test missing information.
- [Connect your iPhone](https://docs.soulacy.io/getting-started/iphone/): pairing,
  network checks, keyboard controls, permissions, and notification troubleshooting.
- [Six worked use cases](https://docs.soulacy.io/use-cases/): notes, handbook Q&A,
  a phone briefing, reviewed learning, Safe Undo, and a checked agent release.
- [Find the failing step](https://docs.soulacy.io/troubleshooting/first-checks/):
  distinguish networking, login, model, tool, delivery, and uncertain-write problems.

Guides track `main`; an installed gateway or iOS build may lag the source.
Safe Undo requires compatible configured resources, learning requires review,
and verification means the configured checks passed, not that every fact is true.

## Personal edition

These installation and usage guides cover self-hosted Soulacy Personal.
See [how the Personal setup works](https://docs.soulacy.io/personal/).

This public repository is the complete Soulacy Personal edition. It is
Apache-2.0 licensed and self-hosted. Personal development, issues, releases, and source history
remain public here.

Contributions use the [Developer Certificate of Origin](DCO.md). Code is
Apache-2.0 licensed; the project name and logos follow the separate
[trademark policy](TRADEMARKS.md).

**Build it. Run it. Fix and learn.**

- **Build it**: describe the automation in plain English in Studio, or start from
  a vetted template. Soulacy drafts the plan, generates the workflow, and checks
  it end-to-end before you save.
- **Run it**: deploy the agent to Soulacy Mobile, Telegram, Slack, Discord, WhatsApp, HTTP, or a
  schedule. These are first class gateway channels, so agents can receive
  requests and return work where you already communicate. One binary, no cloud required.
- **Fix and learn**: when a run fails, Debug in Studio explains it in plain
  English and proposes a fix you can preview. Successful repairs become
  regression tests, and Soulacy shows you what it's learned over time.

[![CI](https://github.com/vmodekurti/soulacy-personal/actions/workflows/ci.yml/badge.svg)](https://github.com/vmodekurti/soulacy-personal/actions/workflows/ci.yml)
[![Release](https://github.com/vmodekurti/soulacy-personal/actions/workflows/release.yml/badge.svg)](https://github.com/vmodekurti/soulacy-personal/releases/latest)
[![Docker](https://img.shields.io/badge/ghcr.io-vmodekurti%2Fsoulacy--personal-blue?logo=docker)](https://github.com/vmodekurti/soulacy-personal/pkgs/container/soulacy)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](LICENSE)

## Genie puts your automation in your pocket

The native iPhone app is where you talk to Genie, run agents, follow their
progress, receive their work, and make decisions when you are away from your
desk. It is also the only device that knows where you are, what is on your
calendar, how you slept, and whether a Focus is on. What that makes possible:

- **Ask once or automate it.** Ask Genie for an answer now, or ask it to build
  a recurring agent. Genie uses the skills, MCP servers, and delivery channels
  actually installed on your gateway and tells you when something is missing.
- **Keep control in the conversation.** See the agents and monitors Genie
  created, inspect their recent work, and pause or cancel them from your phone.
- **Approve on the lock screen.** A run that needs your yes shows up as a Live
  Activity with Approve and Deny, with Face ID for high-risk tools. The approval
  is a durable record on your gateway, not a prompt inside someone's cloud.
- **Phone sensors as declared tools.** `location.current`, `calendar.events`,
  `health.summary`, `focus.status`, and more are available only to an agent whose
  `SOUL.yaml` lists them, and only after you flip the matching toggle on the phone.
- **Signals that stay on your network.** Sleep, steps, and location feed agents
  and adaptive memory on hardware you own, with a local model if you choose.
- **Location triggers.** `trigger: location` runs an agent when you arrive or leave.
- **Siri, Shortcuts, and CarPlay.** "Talk to Planner in Soulacy" works on the
  phone, on AirPods, and in the car. Approvals always wait for the phone.
- **Share sheet, widgets, and durable delivery.** File anything into a knowledge
  base from any app; scheduled results land in an inbox that survives a missing push.

Read [Soulacy on iPhone](https://docs.soulacy.io/iphone/), then
[connect your phone](https://docs.soulacy.io/getting-started/iphone/) and
[build a brief from its signals](https://docs.soulacy.io/use-cases/phone-brief/).

## Why Soulacy

**The one hard reason.** Nothing risky happens unless you approved it, or
you can point to the line that allowed it.

Every other option makes what an agent may do a matter of trust: code someone
wrote, a canvas someone configured, or a service in someone else's cloud. In
Soulacy it is a property of the runtime. Agents fail closed by default, and
every exception is a line in a YAML file you can read. So for any action an
agent ever takes, you can answer one of two questions: who approved it, or
which line permitted it.

Do not take our word for it. Check it in five minutes on your own machine:

1. **Ask for something risky.** Write a small agent and ask it to delete a file. It cannot: system tools are not even offered until the agent's ID is listed in `runtime.allow_system_agents` in your config **and** the agent declares `capabilities: [system]`. It is a per-agent list, not a yes/no switch: stricter than a boolean, on purpose.
2. **Turn them on and ask again.** Now the agent stops and waits for your approval before the privileged step runs.
3. **Schedule it for 3 a.m.** The same step is refused because nobody is there to approve it, until the agent's file says `unattended: true`.
4. **Read the diff.** Every change that made the agent more capable is a line you wrote in a file you can read, review, and roll back. Safe Undo covers the changes it makes.

**The simple version.** Soulacy is a private system that runs your AI agents.
You describe an agent in one file. It runs on a computer you control. You reach
it from your phone or your chat apps. A privileged action needs a recorded
approval or an explicit configuration grant.

- **Yours, on your hardware.** Code frameworks leave you to build and host the
  application. Visual builders need a server stack. Hosted agent services keep
  your agents in their cloud. Soulacy is one binary that runs on a laptop, a
  $5 VPS, or a Raspberry Pi, with the web UI, login, channels, and schedules
  already inside it.
- **One readable file.** Not a program you write, not a canvas you drag boxes
  around. A Soulacy agent is a single YAML file anyone can read, review in a
  pull request, and roll back. Studio can write it from plain English and
  repair it when it breaks.
- **Safety you cannot forget to add.** Elsewhere, approvals and guardrails are
  something you wire in per project. Soulacy's runtime enforces them for every
  agent: confirmations for risky tools, the intent gate against injected
  instructions, a sandbox for tool code, and Safe Undo for reversible changes.

Building agents into a product of your own? A code framework or vendor SDK
fits better. Want a drag-and-drop canvas for business workflows? A visual
platform fits better. Soulacy is for people who want their own agents running
privately, reachable from their phone, without building or renting the system
around them. See the [full comparison](docs/comparison-chart.md).

| | Soulacy | n8n / Flowise / Dify | LangGraph / AutoGen |
|---|---|---|---|
| **Deploy** | Gateway with embedded UI; [requirements vary](docs/deployment/footprint.md) | Docker + Postgres + Redis | Python package |
| **Config** | One YAML file per agent | Visual editor (brittle exports) | Code |
| **Runs on** | Laptop, VPS, Raspberry Pi | Needs a server stack | Dev machine |
| **LLM** | Any: local or cloud | Mostly cloud | Any |
| **No-code** | GUI included in binary | Yes | No |

The field is crowded with frameworks that assume you want to write Python and deploy to the cloud. Soulacy is for people who want agents that run as simply as `ollama run llama3`.

---

### Install

### Cloud launchers

[Deploy to AWS](https://us-east-1.console.aws.amazon.com/cloudformation/home?region=us-east-1#/stacks/create/review?templateURL=https%3A%2F%2Fsoulacy-public-deploy-633654243571.s3.us-east-1.amazonaws.com%2Fcloudformation.yaml&stackName=SoulacyPersonal)
· [Deploy to Azure](https://portal.azure.com/#create/Microsoft.Template/uri/https%3A%2F%2Fraw.githubusercontent.com%2Fvmodekurti%2Fsoulacy-personal%2Fmain%2Fdeploy%2Fazure%2Fazuredeploy.json)
· [Deploy to Railway](https://railway.com/deploy/soulacy-personal?utm_medium=integration&utm_source=button&utm_campaign=soulacy-personal)
· [Deploy to Render](https://render.com/deploy?repo=https%3A%2F%2Fgithub.com%2Fvmodekurti%2Fsoulacy-personal)
· [Deploy with Coolify](docs/deployment/cloud.md#coolify)

AWS and Azure provision the production-shaped Postgres + Qdrant stack. Render,
Railway, and Coolify provide simpler single-container Personal deployments with
persistent workspace storage. See the [cloud deployment guide](docs/deployment/cloud.md)
for setup and security details.

Each cloud path ends the same way: open the HTTPS URL with the deployment's
login key, choose **Mobile → Pair a device**, and scan the short-lived QR code
from Soulacy for iOS. The permanent gateway key is never placed in the QR code.

### One line: macOS & Linux

```bash
curl -fsSL https://raw.githubusercontent.com/vmodekurti/soulacy-personal/main/install.sh | bash
```

What it does, with zero questions asked:

1. Downloads the matching release tarball when one exists; otherwise builds from source (requires `git`, Go 1.26.6+, and `npm` for the GUI build).
2. Builds the Svelte GUI and compiles `soulacy` (the gateway) + `sy` (the CLI).
3. Installs both binaries into `~/.local/bin` (no `sudo`).
4. Prints clear next steps + offers to launch the gateway on the spot.

When you run `soulacy serve` (either right away or later), the gateway prints a one-time banner with the URL and a freshly-generated API key. Then open <http://127.0.0.1:18789>, paste the key, and you're in. The runtime workspace (`~/.soulacy/soulspace/`), config file, starter agent, and API key are all created automatically on first launch. You never have to touch a config file.

Overrides:

```bash
# install from a branch / tag / sha
SOULACY_REF=feature/integrated-roadmap curl -fsSL https://raw.githubusercontent.com/vmodekurti/soulacy-personal/feature/integrated-roadmap/install.sh | bash

# install system-wide (uses sudo)
SOULACY_PREFIX=/usr/local curl -fsSL https://raw.githubusercontent.com/vmodekurti/soulacy-personal/main/install.sh | bash
```

### From a local checkout

```bash
git clone https://github.com/vmodekurti/soulacy-personal
cd soulacy-personal
./install.sh                  # same behavior; will offer LaunchAgent setup on macOS
```

### Docker: guided deploy script (recommended)

From a checkout, [`scripts/docker-deploy.sh`](scripts/docker-deploy.sh) builds the image, runs
the container, publishes a host port, waits for the gateway to become healthy,
and prints the URL plus the real API key. Every parameter can be entered
interactively, passed as a flag, or set via an environment variable.

```bash
git clone https://github.com/vmodekurti/soulacy-personal
cd soulacy-personal
./scripts/docker-deploy.sh                       # interactive, prompts for each setting
./scripts/docker-deploy.sh --yes                 # accept defaults, no prompts
./scripts/docker-deploy.sh --host-port 9000      # publish on a different host port
```

When it finishes it prints a summary like:

```
  Deployed:   soulacy
  URL:        http://localhost:9000
  API key:    sy_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
  Logs:       docker logs -f soulacy
  Shell:      docker exec -it soulacy bash
  Stop:       docker rm -f soulacy
```

Useful flags: `--host-port`, `--container-port`, `--name`, `--data-dir`,
`--api-key`, `--no-build`, `--yes`. Run `./scripts/docker-deploy.sh --help` for the
full list.

### Docker: embedded storage (no separate database service)

Build the image, then run it. Note two requirements: bind to `0.0.0.0` inside
the container (otherwise the published port can't reach the gateway), and choose
your host port via the left side of `-p`.

```bash
docker build -t soulacy .
docker run -d --name soulacy \
  -p 9000:18789 \
  -e SOULACY_SERVER_HOST=0.0.0.0 \
  -e SOULACY_LLM_PROVIDERS_OLLAMA_BASE_URL=http://host.docker.internal:11434 \
  -v ~/.soulacy:/home/soulacy/.soulacy \
  soulacy
```

> **Reaching a host-side Ollama:** inside the container `localhost` is the
> container itself, so a local Ollama on your machine is *not* at
> `localhost:11434` from the gateway's view. Point it at the host with
> `SOULACY_LLM_PROVIDERS_OLLAMA_BASE_URL=http://host.docker.internal:11434`
> (shown above). On Linux also add `--add-host host.docker.internal:host-gateway`.
> Cloud LLM providers (OpenAI, Anthropic, etc.) need none of this: outbound
> internet works by default. `scripts/docker-deploy.sh` handles all of this via
> its `--ollama-host` flag (defaulting to `host.docker.internal:11434`).

Open [http://localhost:9000](http://localhost:9000). The gateway generates an API
key on first run and stores it in the mounted config; read it back with:

```bash
docker exec soulacy sh -c 'grep api_key ~/.soulacy/config.yaml'
```

### Docker: full stack (Postgres + Qdrant + GUI)

```bash
curl -O https://raw.githubusercontent.com/vmodekurti/soulacy-personal/main/docker-compose.yml
curl -O https://raw.githubusercontent.com/vmodekurti/soulacy-personal/main/.env.example
cp .env.example .env   # set POSTGRES_PASSWORD, your LLM key, and SOULACY_PORT
docker compose up
```

The compose file publishes `${SOULACY_PORT:-18789}` on the host: set
`SOULACY_PORT` in `.env` to change it. Open
[http://localhost:18789](http://localhost:18789) (or your chosen port).

Agents that need authorized subscription content can use encrypted,
explicitly granted [authenticated website connections](docs/agents/authenticated-connections.md).
Capture works from the Website Access page without shell access, with a remote
CLI capture flow available as a fallback.

### Running CLI commands against a container

The image bundles the `sy` CLI. There's no SSH: use `docker exec`:

```bash
docker exec -it soulacy bash        # interactive shell inside the container
docker exec -it soulacy sy status   # run a single CLI command
```

Inside the container `sy` auto-discovers the gateway and its API key from the
mounted config, so no flags are needed.

### Python SDK (experimental)

> **Experimental, not yet published to PyPI.** The Python SDK lives in
> [`sdk/python`](sdk/python) and currently has no test coverage. Install it
> from source until a release is published:
>
> ```bash
> pip install ./sdk/python
> ```

---

## Quick start

```bash
# List loaded agents
sy agent list

# Chat with an agent
sy chat --agent system "Hello!"

# Check gateway status
sy server status

# Validate an agent definition, including provider/model fit
sy agent validate examples/agents/hello-world/SOUL.yaml

# Run local diagnostics
sy doctor

# Stream live event log
sy logs --follow
```

---

## Configuration

Default config is created at `~/.soulacy/config.yaml` on first run.

```yaml
server:
  host: "127.0.0.1"
  port: 18789
  api_key: ""          # set to protect the gateway

llm:
  default_provider: ollama
  providers:
    ollama:
      base_url: "http://localhost:11434"
      model: "llama3"
```

All fields can be overridden with environment variables: `SOULACY_<SECTION>_<KEY>`.  
Full reference: [docs/configuration/index.md](docs/configuration/index.md)

---

## What an agent looks like

```yaml
# ~/.soulacy/agents/daily-briefing/SOUL.yaml
id: daily-briefing
name: Daily Briefing
trigger: cron
schedule:
  cron: "0 7 * * *"   # 7 AM every day
  output:
    channel: "telegram-daily-briefing"
    to: "123456789"
    bot_name: "Daily Briefing Bot"

llm:
  provider: ollama
  model: llama3.3:70b

tools:
  - name: get_weather
    python_file: tools/get_weather.py
    parameters:
      type: object
      properties:
        location: { type: string }
      required: [location]

system_prompt: |
  Every morning, fetch the weather for Chicago and send a
  2-sentence briefing to Telegram.
```

That's it. No boilerplate, no decorators, no SDK imports. Drop the file in, and Soulacy picks it up without a restart.

---

## Architecture

```
┌─────────────────────────────────────────────┐
│                  Gateway                     │
│  REST API  ·  WebSocket  ·  Embedded GUI     │
└──────────┬──────────────────────┬────────────┘
           │                      │
    ┌──────▼──────┐        ┌──────▼──────┐
    │   Runtime   │        │   Channels   │
    │  (engine)   │        │  Slack/TG/   │
    └──────┬──────┘        │  Discord/HTTP│
           │               └─────────────┘
    ┌──────▼──────────────────────────────┐
    │              Storage                │
    │  SQLite (default)  ·  Postgres      │
    │  sqlite-vec        ·  Qdrant        │
    └─────────────────────────────────────┘
```

---

## Development

```bash
git clone https://github.com/vmodekurti/soulacy-personal
cd soulacy-personal
make all          # builds GUI + Go binaries
make install      # installs to /usr/local/bin
make test         # runs Go tests
make docker-up    # starts full stack in Docker
```

See [docs/FRAMEWORK_OVERVIEW.md](docs/FRAMEWORK_OVERVIEW.md) for architecture details.

---

## License

Apache 2.0: see [LICENSE](LICENSE).
