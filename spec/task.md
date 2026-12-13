# task.md — атомарный план

Протокол для каждого шага:
- **До правки:** гипотеза в 2–3 строки (что меняется и почему смежные модули не ломаются). Пишется в `spec/log.md`.
- **После прогона:** если результат расходится с ожиданием, сначала пишем RCA в `spec/log.md` (ожидалось → произошло → причина в коде), потом фикс.

Обозначения: **V** — верификация, **R** — критерий отката.

## Фаза 0. Каркас

| # | Что меняем | V | R |
|---|---|---|---|
| 0.1 | `go mod init`, структура `cmd/` и `internal/`, Makefile, CI (vet, staticcheck, test -race; матрица linux, macos, windows). Записать SHA upstream в `spec/UPSTREAM` | `make check` зелёный на 3 ОС | — |
| 0.2 | Записать golden-фикстуры: прогнать Python-харнесс с `tests/fake_providers.py` по 10 сценариям (простой ответ, bash, таймаут, правка transcript, ошибка API → last_good, картинка, steer, compaction, context_full, interrupt). Сохранить в `testdata/golden/` | файлы есть, сценарии воспроизводимы дважды подряд с одинаковым результатом (после нормализации) | сценарий недетерминирован → нормализовать или исключить, зафиксировать в log.md |
| 0.3 | Скопировать `src/freehand/web` в `web/`, встроить через `go:embed` | `go test ./web` — все файлы на месте, sha совпадают | — |

## Фаза 1. Фундамент

| # | Что меняем | V | R |
|---|---|---|---|
| 1.1 | `internal/home`: пути, `FREEHAND_HOME`, атомарная запись, 0600, lock (flock/LockFileEx) | `go test ./internal/home` — гонка двух процессов за lock; kill во время записи не оставляет битый файл | — |
| 1.2 | `internal/config`: `config.json`, сервисные пресеты, connections | чтение конфигов из `testdata/py013` → запись → `diff` семантически пуст | расхождение формата → стоп, RCA |
| 1.3 | `internal/transcript`: `RawMessage` items, sha, last_good, repair непарных вызовов | round-trip `testdata` побайтово равен исходнику (R1/R2) | неравенство → пересмотреть I5 в design |
| 1.4 | `internal/proc`: kill-tree POSIX/Windows, поиск bash | **A5** на 3 ОС | Job Object не убивает внуков → `taskkill /T` fallback, обновить design §2.5 |
| 1.5 | `internal/tool`: bash, усечение 40000, head/tail при выводе > 4 МБ, фильтр env, хуки pre/post | табличные тесты; вывод 1 ГБ не поднимает RSS > 50 МБ | — |

## Фаза 2. Провайдеры (только fake-сервер, без реальных API)

| # | Что меняем | V | R |
|---|---|---|---|
| 2.1 | Интерфейс `Provider` + SSE-парсер + ретраи и idle-timeout | тесты: обрыв стрима, 429/5xx, idle 300 с (с виртуальными часами) | — |
| 2.2 | `openai_chat` с host-ветками (DeepSeek, Moonshot, Z.ai, Mistral, OpenRouter) | golden-запросы совпадают с записанными Python (JSON-эквивалентность) | — |
| 2.3 | `openai_responses` SSE | golden | — |
| 2.4 | `openai_responses` WebSocket + `steer` + fallback на SSE | тест с fake WS (порт `fake_ws.py`) | WS нестабилен → отключить по умолчанию, оставить за флагом |
| 2.5 | `anthropic` raw HTTP + Vertex URL + cache breakpoints (чек-лист R3) | golden | — |
| 2.6 | `auth`: OAuth PKCE ChatGPT (callback 127.0.0.1:1455), refresh, `auth.json`, Google ADC | тест с fake OAuth-сервером | — |

## Фаза 3. Агентный цикл

| # | Что меняем | V | R |
|---|---|---|---|
| 3.1 | `internal/agent`: run_turn, status-line, journal, meta, лимиты | **A3** по 10 сценариям | расхождение → RCA по конкретному item, не подгонять нормализацией |
| 3.2 | Правка transcript (pre-turn и mid-turn) | **A4** | — |
| 3.3 | Восстановление после ошибок (last_good, strip images/reasoning, context_full) | golden-сценарии ошибок | — |
| 3.4 | Compaction (opt-in) | golden | — |
| 3.5 | `calltrace` (blobs и requests jsonl) | формат совпадает с `calltrace.py:4-26` | — |

## Фаза 4. Сессии и CLI

| # | Что меняем | V | R |
|---|---|---|---|
| 4.1 | `internal/session`: хранилище, trust, trash, workspaces, `context_block` (AGENTS.md, CLAUDE.md, skills) | **A7** | — |
| 4.2 | `cmd/freehand`: `-p/--print`, `--json`, `-c`, `--resume`, `--fork`, `--model`, `--effort`, `login`, `logout`, `status`, `models`, `sessions`, `doctor`, `gc` | e2e: `freehand -p "..."` против fake-провайдера; `--help` совпадает по набору флагов с Python | — |
| 4.3 | Line-mode REPL (`!cmd`, slash-команды из `usercommands`) | e2e через pipe stdin | — |
| 4.4 | `snapshots` + `/undo` + rewind | тест на временном git-репозитории (R10) | — |

## Фаза 5. Сервер

| # | Что меняем | V | R |
|---|---|---|---|
| 5.1 (готово) | `internal/control`: актор сессии, EventLog с seq | `go test -race`, `goleak` | — |
| 5.2 (готово) | `internal/server`: auth middleware | **A10** | — |
| 5.3 (готово; 5.3b/5.3c — маршруты, connections, лимиты, титулы, хуки, подсказки, rewind-preview kept/conflict (`Snapshots.PreviewRestoreTo`), кэш списков моделей) | Маршруты GET/POST сессий + SSE (hello, Last-Event-ID) | порт `tests/test_server*.py` на Go httptest | — |
| 5.4 | `workbench`: files, git, scripts, terminals (PTY/ConPTY), SQLite | тесты workbench + терминал echo на 3 ОС | ConPTY нестабилен → терминалы на Windows за флагом |
| 5.5 | `html_preview`, export, gitflow, mcp (stdio и HTTP, unix-sockets), acp | порт соответствующих тестов | — |
| 5.6 (готово) | `freehand web` (`--background`, `web.json`, idle 600 с, замена при смене build) | e2e | — |
| 5.7 (готово: сьют скопирован в `testdata/browser` с прослойкой `freehand`; 41 passed, 5 skipped `inprocess`, 0 failed — log.md 5.7) | **A6**: Python browser-сьют против Go | `FREEHAND_BIN=... pytest --suite=browser --require-browser` | падение → RCA по маршруту, фикс на стороне Go (JS не трогаем) |

## Фаза 6. Wails-десктоп

| # | Что меняем | V | R |
|---|---|---|---|
| 6.1 | Каркас Wails v2, сервер in-process, проксирующий AssetHandler, desktop-origin в auth (R8) | окно открывает UI, A10 в desktop-режиме | AssetHandler ломает SSE → навигация на `http://127.0.0.1:port` напрямую |
| 6.2 | `desktop-bridge.js`: 13 методов + событие `command` | **A8** (smoke) | — |
| 6.3 | Меню, shortcuts, single-instance, bounds, last folder | ручной чек-лист + unit на валидацию accelerator | — |
| 6.4 | Уведомления (нативные; fallback-окно) | ручная проверка на 3 ОС | R7 → fallback-окно по умолчанию на macOS |
| 6.5 | Автообновление через GitHub Releases, sha512, busy-guard | тест с fake GitHub API | — |
| 6.6 | Пакеты: dmg/zip, AppImage/deb, NSIS для Windows; CI `desktop-release` | артефакты собираются, A9 по размерам | — |

Статус фазы 6: 6.1, 6.2 — готово (A8 на Windows: код 0; откат R: прямая навигация на 127.0.0.1, мост — HTTP `/desktop/*`); 6.3 — готово, ручной чек-лист pending; 6.4 — нативные уведомления Wails, fallback — attention (второго окна в Wails v2 нет), ручная проверка 3 ОС pending; 6.5 — готово (fake GitHub API); 6.6 — Windows exe/zip собраны локально, NSIS — нет makensis (CI), AppImage/deb не собираются (tar.gz), CI-файл не запускался.

## Фаза 7. Приёмка

| # | Что меняем | V |
|---|---|---|
| 7.1 | `scripts/bench.sh`: размер, старт, RSS | **A9** |
| 7.2 | Прогон A1–A10, итоговый отчёт в `spec/log.md`: что сработало с первого раза, где пришлось менять дизайн | все Go |
| 7.3 | (Отложено, non-goals) Bubble Tea TUI, limits/stats/suggestions, Harbor, Copilot | отдельные задачи |

Статус фазы 7: 7.1 — готово (`scripts/bench.sh`, `bench.ps1`; A9 Go на Windows и Linux); 7.2 — готово: A1–A20 Go там, где их можно прогнать здесь; не проверено здесь — macOS/Linux GUI, macOS kill-tree, NSIS/AppImage/dmg, CI (таблица в log.md §7.2).

## Выполнение агентами

- Фазы 1 и 2 параллелятся по пакетам: у каждого агента свой каталог `internal/<pkg>`, общих файлов нет.
- Фаза 3 требует 1 и 2; фазы 4 и 5 требуют 3.
- Фаза 6 стартует после 5.2.
- Каждый агент — Opus 5.5, получает: этот файл, `design.md`, свой шаг, протокол гипотеза → RCA.

## Дополнение: профиль local-engine, OutputFilter, Swarm (вставляется между Фазами 3 и 4)

| # | Что меняем | V | R |
|---|---|---|---|
| L.1 | `tool.OutputFilter`: Clean, Priority, External, Chain; корпус логов `testdata/outputs/` (go, cargo, pytest, npm, msbuild — синтетические) | **A15** | экономия < 60% → подобрать паттерны/лимиты, RCA в log.md; не ослаблять критерий без согласования |
| L.2 | `pwsh` как шелл (конфиг `shell`), UTF-8 вывод | kill-tree тест A5 для pwsh | — |
| L.3 | `provider` Chat: `lora_adapter`, 507 → `ErrKVExhausted`, 404 → `ErrNoAdapter`, общий `http.Client` с пулом ≥ 16 | **A14** (часть провайдера) | — |
| L.4 | `agent.Profile`, статичный `prompt-local.md`, append-only (без reload) | **A11**, L2-тест | — |
| L.5 | Чекпоинт (порог, 507, архив цепочек, R19) | **A14** (часть агента) | — |
| L.6 | `log/train.jsonl` | **A16** | — |
| R21 (готово) | Ошибки API в append-only → чекпоинт вместо переписывания истории | `TestAppendOnlyErrorCheckpoint*` | — |
| S.1 (готово) | `internal/swarm`: Prefix (build + freeze + sha), worktree на агента (gitflow) | **A12** | — |
| S.2 (готово) | Оркестрация: N горутин, общий клиент, отмена, отчёт | **A13** | — |
| S.3 (готово; флаги `--plan`, `--tasks`, `-j`, глобальные `--provider/--api-base/--model/--api-key-env`; log.md S/R21) | CLI `freehand swarm` (после 4.2) | e2e против fake-движка | — |

Зависимости: L.1–L.3 параллельны и могут идти сейчас (не требуют агентного цикла); L.4–L.6 — после 3.1; S.* — после L.4 и 4.1.

## Дополнение: Executor (раздел 7), выполняется после Фазы 4, до Фазы 5

| # | Что меняем | V | R |
|---|---|---|---|
| W.1 | `shell: auto` с `powershell.exe` 5.1; описание инструмента по шеллу; работа без git (snapshots/doctor/REPL) | **A17** | 5.1 ломает UTF-8 вывод → принудительная кодировка в преамбуле, RCA |
| X.1 | `tool.Executor` + `local` (обёртка над текущим Bash без изменения поведения) | все существующие тесты + A3 без изменений | — |
| X.2 | `internal/sandbox`: `wsl` + bwrap, проверка в Start, путь Windows→WSL, kill по PID/метке | **A18**, **A19** | bwrap нестабилен/нет userns → `wsl --import` как запасной, обновить design §6 |
| X.3 (готово) | Конфиг `executor`, `wsl.*`, интеграция в агент и REPL/doctor | **A20** | — |

Зависимости: W.1 ∥ X.1 → X.2 → X.3.
| X.2b (готово) | `freehand sandbox-host` (linux) + протокол stdin/stdout; `sandbox.WSL` переведён на один `wsl.exe` на дистрибутив; семафор; падение хоста | **A18**, **A19** повторно; стресс: 3 прогона A19 подряд без сбоя службы WSL | сбой повторяется → `wsl --import` (откат) |

## Дополнение: Workspace `worktree` | `vg` (раздел 8)

| # | Что меняем | V | R |
|---|---|---|---|
| V.1 (готово) | `internal/workspace`: интерфейс + `Worktree` (перенос текущего поведения Swarm за интерфейс) | **A21** | — |
| V.2 (готово; контракт CLI сверен по исходникам vg — log.md V) | `VG`: вызовы CLI через обёртку и Executor, разбор JSON, коды 6/7, заглушка `vg` для тестов | **A22**, **A25** | контракт CLI не совпал с заглушкой → сверить с `agent-kit/skills/vg-agent/SKILL.md`, RCA |
| V.3 (готово) | Цикл сдачи: Fix → сообщение модели → повтор; лимит; Stale | **A23** | — |
| V.4 (готово; `-p` и swarm; интерактив и продолжение с vg — отказ; снапшоты и git-панель в черновике выключены сообщением) | Swarm и одиночная сессия: `--workspace`, конфиг `workspace`, `vg.*`; заметка в описании инструмента; снапшоты/workbench без `.git` | **A24**, W1–W2 | снапшоты не работают без git → отключить в `vg`, сообщение |
| V.5 (готово) | `doctor`: строка workspace (режим, версия `vg`, доступность обёртки) | e2e | — |
| V.6 | Живая проверка на стенде | **A26** (вручную, по согласию) | — |

Зависимости: V.1 → V.2 → V.3 → V.4 → V.5; V.6 — после согласия владельца.

## Дополнение: готовность к боевой нагрузке (раздел 9)

| # | Что меняем | V | R |
|---|---|---|---|
| H.1 (готово) | Восстановление после паники в акторе, ходе, обработчиках HTTP | **A29** | — |
| H.2 (готово) | Лимиты HTTP, подписчиков, параллельных ходов, обратное давление | **A32** | лимит ломает A6 → поднять значение по умолчанию, RCA |
| H.3 (готово) | Остановка: порядок закрытия, срок 5 с | **A31** | — |
| H.4 (готово) | Диск: пороги, авто-gc, обработка ENOSPC | **A33** | — |
| H.5 (готово) | `/api/health`, структурный журнал | тест маршрута, нет секретов в журнале | — |
| H.6 (готово) | Нагрузочный тест и соак-скрипт; устранение найденных утечек (каждая — RCA) | **A27**, **A28** | — |
| H.7 (готово) | Аварийное завершение процесса | **A30** | — |
| H.8 (готово; `wsl.worktree_root` подключён к worktree swarm в режиме `executor: wsl` — F-2) | Открытые пункты: `wsl.worktree_root`, ключ хоста, `executor` при resume, описание инструмента | A19/A20 повторно | — |
| H.9 (готово; плюс тест точек в ключах конфига и защита от настоящего `vg` в тестах) | Swarm+`vg` с отказами (после V.4) | **A34** | — |
| H.10 (готово) | CI-матрица, `make ci`, релизные артефакты с суммами (без публикации) | **A35** | — |
| F.1 (готово) | Гонка записи в stderr из горутин swarm: вывод под замком | `-race -count=20` (WSL) | — |
| F.2 (готово) | `wsl.worktree_root` → worktree swarm и сессий в режиме `executor: wsl` | тест + реальный WSL | — |
| F.3 (готово) | Закрытие простаивающих сессий (`session_idle_close_min`), инкрементальное чтение журнала для `asked`, причина в строке отчёта swarm без секретов, общий замок снимков папки | тесты F-3a…F-3d, замеры в log.md | — |
| F.4 (готово) | Финальная приёмка A1–A35 | таблица в log.md | — |

Зависимости: H.1–H.5, H.7, H.8, H.10 параллельны V.*; H.6 после H.1–H.3; H.9 после V.4.

## Дополнение: качество (раздел 10)

| # | Что меняем | V | R |
|---|---|---|---|
| Q.1 | Независимое ревью: session, control, server, agent, provider, tool, proc, sandbox, snapshots, workspace, swarm; исправления с тестом | **A36** | исправление ломает golden (A3) → откат правки, RCA |
| Q.2 | Тесты поведения для session, cmd/freehand, control, server, proc | **A37** | тест нестабилен в 20 повторах → убрать/переписать, RCA |
| Q.3 | Фаззинг разборщиков | **A38** | — |
| Q.4 | Единый список ключей конфига, предупреждение о неизвестных | **A39** | предупреждение ломает A6/золотые выводы → только stderr/doctor |
| Q.5 | README.md | **A40** | — |
| Q.6 | `wsl.worktree_root` для worktree веб-сессий | **A41** | ломает A6 → откат, RCA |
| Q.8 | Дефекты, оставленные ревью и найденные при написании README | у каждого тест, падающий до правки | не воспроизводится → «не подтверждено», код не трогаем |
| Q.7 | Итоговая проверка, таблица A36–A42 в log.md | **A42** | — |
| Q.9 | Команды CLI, остававшиеся заглушками: `trace`, `skills`, `stats`, `update`, `check`, `sessions export --html` (раздел 11) | **A43**–**A48** | команда требует внешней службы в тесте → интерфейс + httptest; `update` никогда не обращается к GitHub и не заменяет файлы вне временного каталога |
| Q.10 | Дефекты, найденные тестами покрытия и фаззингом (Q.2, Q.3): пустой ввод `login`, секрет в экранированном JSON вывода `vg` (и `swarm.Redact`), ключ конфига с ведущим `:`, повторённый ключ конфига, пустой `ErrorDetail`, обрезка цитаты тайм-аута посреди буквы | **A49**: `go test ./cmd/freehand ./internal/workspace ./internal/swarm ./internal/config ./internal/provider ./internal/tool -run 'LoginWithNoInputSaysWhy\|VGSecretSpelledWithJSONEscapes\|RedactSecretSpelledWithJSONEscapes\|AKeyStartingWithAColonIsKeptAsWritten\|DuplicateKeyIsReadTheSameEverywhere\|ErrorDetailIsNeverEmpty\|TimeoutMessageIsText'`; затронутые цели фаззинга — `go test ./<pkg> -run '^$' -fuzz '^FuzzXxx$' -fuzztime 30s` | правка ломает golden (A3) → откат, RCA |
| Q.11 | Устойчивость на Windows и между процессами: чтение файла состояния в момент его замены переименованием; kill-tree под нагрузкой (RCA до правки); замок session.json между процессами | **A50**: `go test ./internal/home ./internal/snapshots -run 'BeingReplaced'`; **A51**: `go test ./internal/proc ./internal/tool -run 'KillTree' -count=200` под нагрузкой; **A52**: `go test ./internal/session -run 'EditInfoAcrossProcesses'` | нестабильность не воспроизводится → «не подтверждено», код не трогаем |
| Q.12 | Файлы выпуска для `update`: рабочий процесс выпуска собирает и прикладывает 6 бинарников CLI и `SHA256SUMS` | **A53**: YAML разбирается; `go test ./internal/release -run 'ReleaseScriptNames'` (имена `scripts/release` = имена, которые ищет `update`, для 6 пар os/arch) | рабочие процессы не запускаются, теги и выпуски не создаются |
| Q.13 | Кто удерживает память после нагрузочного теста A27 (RCA Q.7-1): путь удержания с доказательством, исправление настоящей причины (утечка продукта → правка и детерминированный тест; артефакт теста → тест, который по-прежнему ловит настоящую утечку) | **A27**: `go test -race -count=20 -run TestLoadSessionsStreamsTurns ./internal/server` (WSL) 20/20 | причина в тесте → правится тест, порог 10 % не поднимается; подложенная утечка (только во временной копии) должна ронять тест |

Порядок: Q.1 ∥ (Q.4 → Q.5) в разных файлах; затем Q.2 ∥ Q.3 ∥ Q.6; Q.7 последним.

## Дополнение: чтение состояния и мелочи (раздел 12)

| # | Что меняем | V | R |
|---|---|---|---|
| Q.14 | `session.Fork`: нечитаемые meta.json / messages.json → ошибка (файлы session/session.go, тесты session) | **A54** | правка ломает тесты Fork/`--fork` → откат, RCA |
| Q.15 | `agent.loadPrompt` / `Start`: нечитаемый prompt.md → ошибка (internal/agent) | **A55** + Golden 16/16 | Golden меняется → откат, RCA |
| Q.16 | `RefreshModels`, `SyncCatalog`: нечитаемый models.json → ошибка без записи (session/models.go) | **A56** | — |
| Q.17 | `stats`: Codex и Claude Code (cmd/freehand/stats.go, справка, README) | **A57** | тест открыл настоящий `~/.codex`/`~/.claude` → стоп, RCA |
| Q.18 | `worktree-add` верстака по `wsl.worktree_root` (internal/workbench, internal/server) | **A58**; A41 остаётся | A41 или тесты верстака падают → откат, RCA |
| Q.20 | `agent.loadConfig`: нечитаемый config.json при первом `Start` → ошибка вместо настроек по умолчанию (находка Q.15) | **A59** + Golden 16/16 | Golden меняется → откат, RCA |
| Q.21 | `provider.SharedClient`: ALPN только `http/1.1` (RCA Q.21-1: живой запрос владельца к api.anthropic.com из веба) | **A60** | ломает WebSocket/пул → откат, RCA |
| Q.19 | Итоговая проверка: build, vet, test, `make ci`, `-race` в WSL, Golden, браузерный набор | A42 повторно | — |

Порядок: Q.14 и Q.16 — один исполнитель (internal/session); Q.15, Q.17, Q.18 параллельно ему; Q.19 последним.
| Q.22 | Обвязка браузерного набора: чтение `DevToolsActivePort` во время записи Chrome (RCA Q.19-1) — повтор при отказе совместного доступа (testdata/browser) | полный набор без ERROR | — |
