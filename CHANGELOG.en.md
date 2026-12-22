# Changelog

[한국어](CHANGELOG.md) · English · [中文](CHANGELOG.zh.md)

All notable changes to VeryForge are recorded here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [Unreleased]

### Added

- **VeryForge identity.** The product, binary, environment variables, container image, package names, detection rules, and documentation use the VeryForge name and `brasalabs6/veriforge-x` repository.
- **New visual identity.** New logo, application icon, favicon, and startup banner.

### Localization (i18n)

- **Five display languages.** English (default), Korean, Chinese, Spanish, and Japanese are selectable in Settings. The user-facing output follows the selected language, while the agents' internal reasoning prompts keep their original language to preserve benchmarked performance.
- **Server console logs and the startup banner are always English,** regardless of the display language, and a test fails if a non-ASCII message enters a log call.
- **Built-in block rules, asset rule notes, and tool descriptions follow the display language.** A value is translated only while it still matches its DB seed text, so user edits stay as written.

### Fixed

- Distinguish task report loading failures from empty reports and offer a retry button. Late responses from a previous task cannot replace the current task report.

## [0.1.0] · 2026-12-22 · Initial VeryForge release

- Initial independent release of VeryForge (`veriforge-x`), derived from the AGPL-3.0 codebase and renamed end to end.
- Includes the Go backend with the embedded Next.js frontend, PostgreSQL storage, the dual-graph exploration engine, the LLM multi-agent pipeline, the recording proxy, the defense and detection pack, and the CI merge gates.
