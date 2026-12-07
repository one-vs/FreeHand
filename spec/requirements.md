# requirements.md — Freehand → Go + Wails

Исходник: `A:\DEV\freehend\FreeHand` (Python 3.10, v0.1.3, ~21.5k строк в `src/freehand`, Electron-оболочка в `desktop/`, vanilla-JS веб-UI ~460 КБ в `src/freehand/web`).
Цель: `A:\DEV\freehend\freehand-go` — один Go-модуль, CLI-бинарник `freehand` и десктоп `Freehand` на Wails.

## 1. Суть проблемы

Сейчас продукт — три рантайма: Python (агент, CLI, HTTP-сервер), PyInstaller-бандл внутри Electron (Node + Chromium) и браузерный JS. Следствия, подтверждённые кодом:

- Десктоп запускает Python CLI отдельным процессом (`main.js:94`), handshake через stdout-JSON + `~/.freehand/web.json`, супервизия пингами, восстановление черновиков при рестарте (`main.js:364-418`). Это много движущихся частей ради «показать локальную страницу».
- Дистрибуция: PyInstaller onedir + Electron ≈ сотни МБ; `install.sh` тянет `uv` и Python 3.12.
- Windows не поддерживается вообще (`cli.py:1169` отказывает на win32; `fcntl`, `killpg`, `os.openpty`, AF_UNIX).

## 2. Измеримая цель

| Метрика | Цель | Как меряем |
|---|---|---|
| CLI-бинарник | один статический файл, ≤ 40 МБ, без внешнего рантайма | `ls -l dist/freehand*` |
| Десктоп-артефакт | ≤ 60 МБ на платформу (без Chromium, системный WebView) | размер `.dmg`/`.AppImage`/`.exe` |
| Холодный старт `freehand --version` | ≤ 50 мс | `hyperfine` |
| Старт веб-сервера до первого `GET /api/ping` = 200 | ≤ 300 мс | интеграционный тест |
| RSS сервера в простое с 1 открытой сессией | ≤ 60 МБ | `ps`/`Get-Process` после 60 с |
| Совместимость данных | Go-версия открывает сессии, `config.json`, `auth.json`, созданные Python 0.1.3, и наоборот | контрактный тест на фикстурах |
| Совместимость HTTP API | существующий веб-UI работает **без изменений JS** (кроме моста `window.freehandDesktop`) | browser-сьют из `tests/` против Go-сервера |
| Платформы | macOS (arm64, amd64), Linux (amd64), **Windows (amd64) — новая** | CI-матрица |

## 3. Жёсткие ограничения

1. **Поведение агента не меняется.** Ровно один инструмент `bash` с полями `command`, `timeout_s`, `description` (`agent.py:273-322`). Самоуправление контекстом: модель правит `transcript.json`, харнесс находит правку по sha256 и подхватывает отредактированный файл (`agent.py:1006-1047`). Статус-строка после каждого хода. Ответ без tool call завершает задачу. AGENTS.md запрещает добавлять: plan mode, todo, суб-агентов, авто-компакцию, approval-промпты.
2. **Форматы на диске байт-совместимы:** раскладка `$FREEHAND_HOME` (`~/.freehand`): `config.json`, `auth.json`, `models.json`, `web.json`, `sessions/<id>/…`, `trace/`, `snapshots/`, `worktrees/`, `trash/`, `workbench.sqlite3`. Внутри сессии — `transcript.json` (`{"items":[...]}` в **нативном** формате провайдера), `log/journal.jsonl`, `.state/meta.json`. Файлы с секретами пишутся с правами 0600; запись атомарная (tmp + rename).
3. **Протоколы провайдеров:** OpenAI Responses (SSE + WebSocket с `response.steer`), OpenAI Chat Completions (с ветками под DeepSeek, Moonshot, Z.ai, Mistral, OpenRouter), Anthropic Messages (+ Vertex-вариант URL, 4 cache breakpoint'а, max_tokens 128000). Ретраи: `request_max_retries` 4, `stream_max_retries` 5, `stream_idle_timeout_ms` 300000.
4. **Безопасность сервера сохраняется 1:1:** только 127.0.0.1, проверка Host/Origin (защита от DNS rebinding), `Content-Type: application/json` для изменяющих запросов, токен в HttpOnly SameSite=Strict cookie `freehand_token_{port}` либо в Bearer, сравнение за постоянное время.
5. **bash-инструмент:** вывод обрезается посередине до 40000 символов, полная копия лежит на диске. По таймауту или отмене убивается **всё дерево процессов** (POSIX: process group; Windows: Job Object). Таймаут от 1 до 86400 с, по умолчанию 120 с. Окружение фильтруется по `shell_environment_policy`.
6. **Windows:** bash берётся из Git Bash или WSL. Если ни того ни другого нет — понятная ошибка при старте, а не падение посреди хода.
7. Тесты никогда не ходят в реальные API (AGENTS.md); вместо этого — скриптованные fake-провайдеры.

## 4. Non-goals (осознанно НЕ делаем)

- **Copilot-провайдер** (`copilot_bridge.py`, Python-only Copilot SDK). Конфиг с `provider: copilot` даёт ошибку «not supported in Go build».
- **Harbor-интеграция** (`integrations/harbor.py`) и контейнерный режим `runtime/run.sh`. Для Go это сводится к «скопировать бинарник в контейнер», отдельной задачей.
- **Переписывание веб-UI** на фреймворк или под Wails-биндинги. JS остаётся как есть и встраивается через `go:embed`.
- **Полный паритет TUI** (prompt_toolkit/rich, ~5.3k строк). В этой задаче — line-mode REPL и `-p/--print`; полноценный Bubble Tea TUI — отдельная задача.
- `limits.py` (вызов `codex` app-server), `stats.py` (парсинг логов Codex/Claude), `suggestions.py` — переносятся в последнюю фазу, их отсутствие не блокирует приёмку.
- Новые фичи и изменение промпта `prompt.md`.
- Нотаризация и подпись (оставляем флаг `allow_unsigned`, как в текущем CI).

## 5. Критерии приёмки (Go / No-Go)

Каждый критерий проверяется командой. No-Go, если не прошёл хотя бы один из пунктов A1–A8.

| # | Критерий | Команда |
|---|---|---|
| A1 | Сборка и статический анализ чистые | `go vet ./... && staticcheck ./... && go build ./...` |
| A2 | Юнит- и интеграционные тесты зелёные с `-race` | `go test -race ./...` |
| A3 | Golden-тест агентного цикла: на записанных сценариях fake-провайдера Go даёт тот же `transcript.json` и `journal.jsonl`, что Python (с нормализацией времени и id) | `go test ./internal/agent -run Golden` |
| A4 | Самоправка контекста: сценарий, где модель через bash укорачивает `transcript.json`, — следующий запрос к модели содержит отредактированные items | `go test ./internal/agent -run TranscriptEdit` |
| A5 | Таймаут bash убивает внуков: `sleep 1000 & sleep 1000` при `timeout_s=1` — через 2 с нет живых потомков (Linux, macOS, Windows) | `go test ./internal/tool -run KillTree` |
| A6 | Контракт HTTP API: Python-сьют `tests/` в режиме `--suite=browser` проходит против Go-сервера (`FREEHAND_BIN=./dist/freehand`) | `pytest --suite=browser --require-browser` |
| A7 | Совместимость данных: сессия, созданная Python 0.1.3, открывается через `freehand --resume <id>` в Go и продолжается; обратное тоже работает | `go test ./internal/compat` |
| A8 | Wails smoke: приложение стартует, страница загружена, мост `window.freehandDesktop` содержит 13 методов, процесс выходит с кодом 0 | `FREEHAND_DESKTOP_SMOKE=1 ./Freehand` |
| A9 | Метрики из §2 укладываются в цели | `scripts/bench.sh` |
| A10 | Безопасность: запросы с чужим Host, чужим Origin, без токена, с `text/plain` → 403 | `go test ./internal/server -run Auth` |
