# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Overview

This is a Go-based Telegram bot that provides an interface to multiple LLM providers (OpenAI and Anthropic). The bot supports text, voice, and image messages with streaming responses.

## Development Commands

### Building and Running
- `task build` - Build the binary (cross-compiled for Linux AMD64)
- `task deploy` - Deploy to remote server with backup
- `task rollback` - Rollback to previous version on remote server

### Testing
- `go test ./...` - Run all tests
- `go test ./internal/...` - Run tests for internal packages

### Code Quality
- `go fmt ./...` - Format code
- `go vet ./...` - Vet code for issues
- `go mod tidy` - Clean up dependencies

## Architecture

### Core Components

**Main Application Flow:**
1. `cmd/main/main.go` - Entry point, dependency injection, bot initialization
2. `internal/config/config.go` - YAML configuration loading
3. `internal/delivery/tgbot/handlers.go` - Telegram bot handlers and routing

**Service Layer:**
- `services/dialog_queue.go` - `DialogQueue`: per-dialog durable job queue (`dialog_jobs`) and its short-lived worker; one job at a time per topic
- `services/turn_service.go` - `TurnService`: runs chat turns, `/retry` (answer regeneration) and scheduled turns
- `services/agent.go` - `Agent`: model, system prompt, tools and step limit for one agent
- `services/runner.go` - `Runner`: the agent loop (model call → tools → mid-turn steering, step by step) with plugin hooks
- `services/retriever.go` - Builds the prompt from the trace, summary and retrieved memory
- `services/llm_client_proxy.go` - Multi-provider LLM client abstraction
- `services/voice_service.go` - Voice transcription via OpenAI Whisper

**Adapter Pattern:**
- `adapters/openai.go` - OpenAI API adapter
- `adapters/anthropic.go` - Anthropic API adapter
- `adapters/streams.go` - Common streaming interface

**Data Layer:**
- `repositories/trace_repo.go` - Conversation trace (user, model and tool events)
- `repositories/dialog_job_repo.go` - Per-dialog queue of messages, reminders and retries
- `repositories/user_repo.go` - User state management
- `models/` - Core data models

### Key Features

**Multi-Provider Support:**
- Configurable models via `config/application.yaml`
- Runtime model switching via `/change_model` command
- Unified streaming interface across providers

**Authentication & Concurrency:**
- User authentication via `ALLOWED_USER_ID` environment variable
- No request rate limiter: the dispatcher serialises work per dialog, and Telegram send limits belong in the delivery layer (`telegram_utils`)
- Dialog identity is the Telegram message thread (forum topic); each topic in the user's DM is an independent conversation, no app-level timeout or counter

**Message Types:**
- Text messages with streaming responses
- Voice messages with transcription + LLM response
- Single photos and photo albums with vision model support (captions optional)

## Configuration

### Environment Variables
- `TOKEN` - Telegram bot token
- `OPENAI_API_KEY` - OpenAI API key
- `ANTHROPIC_API_KEY` - Anthropic API key
- `ALLOWED_USER_ID` - Comma-separated list of allowed Telegram user IDs
- `REMOTE_HOST` - Remote server for deployment

### Application Config
Edit `config/application.yaml` to:
- Add/remove supported models
- Tune memory, retrieval and compaction thresholds

### Bot Commands
- `/start` - Welcome message
- `/retry` - Regenerate the last final answer (keeps tool calls and results)
- `/current_model` - Show current model
- `/change_model` - Switch between available models
- `/cancel` - Cancel current request

## Database

Uses an on-disk SQLite database (WAL mode, `_txlock=immediate`) for:
- User state (current model)
- The conversation trace and per-dialog event queue
- Memory (preferences, facts, episodes) and reminders

## Deployment

The bot is designed for deployment to a remote Linux server using:
- Task runner for build/deploy automation
- Supervisor for process management
- SSH/rsync for file transfer
- Automatic backup/rollback capabilities