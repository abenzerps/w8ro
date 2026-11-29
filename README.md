<p align="center"><img src="docs/assets/w8ro.svg" width="72" height="72" alt="w8ro"></p>
<p align="center"><b>Your AI subscriptions, at your command.</b></p>
<p align="center">An open-source local AI gateway with an OpenAI-compatible API, managed from your terminal.</p>

```sh
curl -fsSL https://w8ro.com/install.sh | sh
```

<p align="center">Runs on macOS 13 or later on Apple silicon, or Ubuntu 24.04 LTS or later on x86_64.</p>

<p align="center"><img src="docs/assets/demo.svg" alt="The w8ro terminal interface moving through accounts, models, quota, platforms, and API keys"></p>

w8ro runs on your machine and puts your AI accounts behind one OpenAI-compatible endpoint. When an account hits its limit, it moves to the next one before the response begins.

> w8ro is an independent project, not affiliated with or endorsed by any provider or tool it connects to.
> Using w8ro may violate your provider's terms and put your account at risk of suspension. See [Compatibility](docs/user/compatibility.md).

- **Private by design.** Credentials stay on your device, requests go straight to your provider, and there is no telemetry.
- **One small binary.** 15 MB, no admin rights, signed updates with `w8ro update`.
- **Made for the terminal.** Accounts, models, quotas, and tools in one interface.

## Providers and platforms

**Providers** · Google Gemini

**Platforms** · <a href="docs/user/tools/hermes-agent.md"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/assets/tools/hermes-agent-dark.svg"><source media="(prefers-color-scheme: light)" srcset="docs/assets/tools/hermes-agent-light.svg"><img src="docs/assets/tools/hermes-agent-light.svg" height="16" alt=""></picture> Hermes Agent</a> · <a href="docs/user/tools/openclaw.md"><img src="docs/assets/tools/openclaw.svg" height="16" alt=""> OpenClaw</a> · <a href="docs/user/tools/opencode.md"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/assets/tools/opencode-dark.svg"><source media="(prefers-color-scheme: light)" srcset="docs/assets/tools/opencode-light.svg"><img src="docs/assets/tools/opencode-light.svg" height="16" alt=""></picture> OpenCode</a> · <a href="docs/user/tools/openai-compatible.md">any OpenAI-compatible tool</a>

## More

[Documentation](docs/user/README.md) · [Architecture](ARCHITECTURE.md) · [Security](SECURITY.md) · [Privacy](https://w8ro.com/privacy/) · [Contributing](CONTRIBUTING.md) · [Third-party notices](THIRD_PARTY_NOTICES.md) · [Contact](mailto:hello@w8ro.com)

Official releases include what is needed to connect accounts; builds from public source run tests and read-only commands ([Building from source](CONTRIBUTING.md#building-from-source)).

Released under the [MIT License](LICENSE). Tool names and logos are trademarks of their respective owners.
