# design.md — архитектура Freehand на Go + Wails

## 1. Отвергнутые альтернативы

### A. Только заменить Electron на Wails, Python-бэкенд оставить сайдкаром
*Соблазн:* минимальный объём работы, агент не трогаем.
*Почему нет:*
- Остаётся главная проблема — PyInstaller-бандл весит ~100+ МБ, а handshake «stdout-JSON + web.json + пинги + рестарт с сохранением черновиков» (`main.js:94-418`) просто переезжает из JS в Go.
- Windows всё равно не заработает: `fcntl`, `killpg`, `os.openpty`, AF_UNIX зашиты в Python-код.
- Цели §2 (≤ 60 МБ, ≤ 50 мс старта) недостижимы.

### B. Переписать и веб-UI: Wails-биндинги вместо HTTP, фронтенд на Svelte или React
*Соблазн:* «нативный» путь Wails, типизированные вызовы Go↔JS.
*Почему нет:*
- Это переписывание ~460 КБ рабочего JS (`app.js` 297 КБ, `workbench.js` 167 КБ) и ~60 HTTP-маршрутов.
- Объём задачи удваивается, и пропадает главный инструмент проверки — существующий browser-сьют (A6), который бьёт по HTTP.
- CLI-режим `freehand web` (UI в обычном браузере) всё равно требует HTTP-сервер, то есть получаем два транспорта вместо одного.

### C. Построчный порт «модуль в модуль», те же 40 файлов и те же потоки
*Соблазн:* проще сверять с оригиналом.
*Почему нет:*
- Python-код держится на общем мутабельном состоянии под GIL (`Controller` + поток на ход + dict-события). В Go это прямой путь к data race, которые `-race` поймает поздно.
- Провайдеры используют SDK `anthropic`, которого 1:1 в Go нет.
- Портировать надо **контракты** (форматы на диске, HTTP, SSE, wire-протоколы провайдеров), а не структуру кода.

### D. Wails v3 (alpha)
*Почему нет:* API ещё меняется. Нужные нам вещи — несколько окон, прозрачное окно уведомлений, single-instance — есть и в v2. Берём **Wails v2** (стабильный); на v3 мигрируем отдельной задачей.

## 2. Выбранное решение

Один Go-модуль. Веб-UI встраивается как есть. HTTP-сервер — единственный транспорт для UI. Wails-оболочка запускает сервер **в своём процессе** (goroutine), а не дочерним процессом.

```
freehand-go/
  cmd/freehand/          CLI (cobra): -p, --resume, login, sessions, mcp, acp, web, doctor, gc…
  cmd/freehand-desktop/  Wails v2 app
  internal/
    home/        раскладка $FREEHAND_HOME, атомарная запись, 0600, файловые блокировки (flock / LockFileEx)
    config/      config.json, сервисные пресеты (session.py:57-115), connections
    transcript/  Items = []json.RawMessage (нативный формат!), sha256, last_good, repair
    provider/    интерфейс + openai_responses (SSE + WS), openai_chat, anthropic (raw HTTP), vertex
    agent/       run_turn, status-line, compaction (opt-in), journal, meta
    tool/        bash: запуск, kill-tree, усечение вывода, фильтр env, хуки
    proc/        posix.go / windows.go: process group | Job Object; PTY | ConPTY
    session/     хранилище сессий, trust, trash, workspaces, context_block
    control/     Controller: актор на сессию, шина событий с seq
    server/      net/http маршруты, auth middleware, SSE, embed web/
    preview/     второй loopback-сервер для HTML-превью
    workbench/   files/git/terminals/scripts, SQLite (modernc.org/sqlite, без CGO)
    snapshots/   приватный git-репозиторий с alternates (git CLI)
    mcp/ acp/ auth/ calltrace/ hooks/ usercommands/ export/ gitflow/
  web/           копия src/freehand/web (go:embed)
  testdata/      фикстуры fake-провайдера + сессии, записанные Python 0.1.3
```

### 2.1 Ключевые структуры

```go
// transcript: НЕ типизируем items — храним сырой JSON провайдера.
type Transcript struct {
    Items []json.RawMessage `json:"items"`
}

type Provider interface {
    Call(ctx context.Context, req Request, sink func(Event)) (Response, error) // стрим
    Digest(resp Response) (items []json.RawMessage, calls []ToolCall, reply string)
    Steer(ctx context.Context, text string) error // только WS-режим Responses, иначе ErrUnsupported
}

type Session struct {        // актор: всё состояние меняет только его goroutine
    inbox  chan Command        // message/steer/interrupt/rewind/config…
    events *EventLog           // кольцевой буфер + seq, подписчики SSE
}
```

### 2.2 Поток управления хода (зеркало `agent.py:1680-1852`)

1. Проверить лимиты `max_turns` и `max_cost_usd`.
2. `reloadIfEdited()`: сравнить sha256 файла с `meta.transcript_sha`.
3. Сбросить заметки харнесса и доставить очередь сообщений пользователя.
4. Если `compaction.enabled` — выполнить компакцию.
5. `provider.Call` со стримом. События стрима уходят в `EventLog` и в SSE.
6. При ошибке восстановиться:
   - откат на `last_good`, если API отверг правку модели;
   - починка непарных tool calls;
   - удаление картинок и reasoning-блоков;
   - `context_full`.
7. `Digest` → вызвать tool calls **последовательно**. Каждый вызов — `tool.Bash(ctx)` с отменой.
8. Снова `reloadIfEdited(midTurn)`: items, добавленные в этом ходе, дописываются после отредактированных.
9. Добавить status-line, атомарно сохранить transcript и meta, затем обновить `last_good`.
10. Нет вызовов → `done` или `replied`.

### 2.3 Инварианты

- **I1.** `transcript.json` на диске всегда валидный JSON: запись только через tmp + `fsync` + rename.
- **I2.** Состояние сессии меняет ровно одна goroutine — её актор. HTTP-хендлеры только шлют `Command` и читают снапшоты.
- **I3.** `seq` событий монотонно растёт. SSE-клиент с `Last-Event-ID` получает недостающие события из буфера, а если они уже вытеснены — `hello` с полным состоянием, как сейчас делает `server.py:1015-1046`.
- **I4.** Каждый запущенный bash-процесс принадлежит группе (POSIX) или Job (Windows), которая убивается при отмене, таймауте или выходе сервера.
- **I5.** Items провайдера никогда не проходят unmarshal → marshal в типизированные структуры. Нужные поля читаем через `gjson`, патчим через `sjson`, поэтому неизвестные поля сохраняются.
- **I6.** Каждый HTTP-запрос проходит auth middleware. Исключение одно — `GET /` с `?token=`, который выставляет cookie и делает redirect.

### 2.4 Wails-оболочка

- `OnStartup`: `server.Start(127.0.0.1:0)` в этом же процессе, затем `window.Navigate(url?token=…)`.
  - В Wails v2 assets раздаёт встроенный AssetServer. Поэтому делаем **проксирующий AssetHandler** на свой `http.Handler`: origin получается `wails://` / `http://wails.localhost`.
  - Auth-проверку Host и Origin в desktop-режиме расширяем на этот origin — это единственное изменение политики безопасности.
- `window.freehandDesktop`: shim-скрипт `desktop-bridge.js` инжектится в страницу и проксирует 13 методов в Wails-биндинги:
  - invoke: `pick-folder`, `last-folder`, `set-shortcuts`, `save-as`, `restart-service`, `check-updates`, `save-ui-state`, `ack-ui-state`, `file-thumbnail`;
  - send: `folder`, `attention`, `focus`, `notify`;
  - событие `command` идёт через `runtime.EventsEmit`.
- `restart-service` превращается в перезапуск горутины сервера. Recovery черновиков упрощается: процесс тот же, но write-ahead файл `draft-recovery.json` сохраняем на случай краша.
- **Уведомления:** нативные — `UserNotifications` на macOS, toast на Windows, libnotify на Linux. Кастомное окно `notice.html` существовало потому, что неподписанное Electron-приложение на macOS не получает уведомлений. Если на неподписанной macOS-сборке нативные не работают — fallback на второе frameless-окно (риск R7).
- **Single-instance:** `options.SingleInstanceLock`.
- **Меню:** `menu.NewMenu` с теми же акселераторами и пользовательскими shortcut'ами.
- **Автообновление:** свой модуль `updates/`:
  - GitHub Releases API: stable → `/releases/latest`, preview → `?per_page=100`;
  - загрузка артефакта и проверка sha512 из манифеста релиза;
  - установка только при `busy:false`;
  - на неподписанной macOS и Linux rpm — ручное скачивание, как сейчас.

### 2.5 Кросс-платформенный слой (`internal/proc`)

| Функция | POSIX | Windows |
|---|---|---|
| kill-tree | `Setpgid` + `kill(-pgid, SIGKILL)` | `CreateJobObject` + `KILL_ON_JOB_CLOSE` |
| file lock | `flock` | `LockFileEx` |
| PTY для терминалов | `creack/pty` | ConPTY (`UserExistsError/conpty`) |
| MCP persistent sockets | AF_UNIX 0600 | AF_UNIX (Win10 1803+), ACL владельца |
| bash | `bash` или `sh -lc` | Git Bash `bash.exe -lc` → WSL `wsl.exe bash -lc` → ошибка |

### 2.5a Сироты при аварийной смерти харнесса (H.7, RCA H.7-3)
На Windows Job Object с KILL_ON_JOB_CLOSE убивает дерево команды, когда умирает харнесс (ОС закрывает последний дескриптор Job). На POSIX группа процессов смерть родителя не замечает, поэтому `kill -9` харнесса оставлял команду хода сиротой. Решение: лидер группы — супервизор, тот же бинарник в служебном режиме `freehand __group <путь> <argv…>` (как `sandbox-host`): запускает команду в своей группе, ждёт её и передаёт код выхода (сигнал повторяет на себе); если харнесс умер (Linux — `Pdeathsig` SIGTERM; везде — `getppid()` сменился, опрос 200 мс), убивает группу `SIGKILL`. Штатное убийство не меняется — харнесс шлёт `SIGKILL` в `-pgid`, супервизор умирает вместе с командой. Включается переменной `proc.Supervisor` (путь бинарника; задаёт `main`), без неё путь прежний — тесты других пакетов и библиотечные вызовы не затронуты. Отвергнуто: `Pdeathsig` на сам шелл (не наследуется потомками: фоновые процессы команды переживут харнесс); уборка групп по записанным pgid при следующем запуске (сирота живёт до него, pgid мог быть переиспользован); cgroups (нужны права/systemd, нет на macOS).

## 3. Карта рисков и точек отказа

| # | Риск | Где проявится | Перехват |
|---|---|---|---|
| R1 | Потеря неизвестных полей items при round-trip (например, `encrypted_content` reasoning у OpenAI) → API отвергнет следующий запрос | provider/transcript | I5 (`RawMessage`) + golden-тест A3, побайтово сравнивающий items с записанными ответами |
| R2 | Python пишет JSON иначе, чем Go (порядок ключей, `ensure_ascii`, разделители) → sha256 расходится, ложная «правка модели» | transcript reload | sha256 считаем только от **файла, который сами записали**, и храним в meta. Формат не канонизируем. Тест: Python-файл → Go читает → правки не обнаружено |
| R3 | Anthropic SDK скрывал детали: ретраи, заголовки `anthropic-version`, beta-флаги, SSE `ping`/`error` | provider/anthropic | Выписать из `providers.py:1129-1400` все заголовки и параметры в чек-лист. Контрактный тест против записанного SSE |
| R4 | Самописный WebSocket-клиент (`wsclient.py`) с прокси | provider/openai_responses | `coder/websocket` + `http.ProxyFromEnvironment`. Fallback на SSE уже предусмотрен дизайном оригинала |
| R5 | Windows: bash отсутствует, CRLF в выводе, пути `C:\` vs `/c/` в `FREEHAND_SESSION` | tool | Проверка `doctor` при старте. В env передаём путь в POSIX-форме для Git Bash. CRLF не трогаем (модель видит как есть) |
| R6 | Data race между SSE-подписчиками и актором | control | I2. Буфер событий под `sync.RWMutex`. `go test -race` в CI обязателен |
| R7 | Нативные уведомления недоступны неподписанному macOS-приложению | desktop | Fallback-окно (порт `notice.js`) за флагом. Проверка вручную на macOS |
| R8 | Wails AssetServer меняет origin → ломаются cookie-auth и Origin-check | server/desktop | Режим `desktop` в middleware с явным allowlist origin'а. Тест A10 в обоих режимах |
| R9 | SQLite без CGO медленнее; конкурентная запись из Python и Go | workbench | `modernc.org/sqlite` + WAL + `busy_timeout`. Объём данных — UI-стейт, некритично |
| R10 | Snapshots с git alternates: поведение зависит от версии git | snapshots | Использовать те же команды git CLI, что `snapshots.py`. Тест на временном репозитории |
| R11 | Ход занимает часы: утечки горутин и дескрипторов при reconnect SSE | server | `context` на каждого подписчика, `goleak` в тестах |
| R12 | Огромный вывод bash (ГБ) | tool | Пишем в файл потоково. В память читаем head+tail ≤ 4 МБ, как в оригинале |
| R13 | Расхождение с upstream: Python-проект продолжает развиваться | весь проект | Фиксируем базу: commit SHA клона в `spec/UPSTREAM`. Синхронизация — отдельной задачей |

## 4. Стратегия проверки

1. **Fake-провайдеры.** Порт `tests/fake_providers.py` на Go (`httptest.Server`, скрипт ответов). Через Python-харнесс записываем golden-фикстуры: запрос → ответ → итоговые файлы.
2. **Контракт HTTP.** Существующий Python browser-сьют направляем на Go-бинарник. Это главный регрессионный щит для UI.
**Корректировка 4.2 (A6, задача 5.7).** Эталонный browser-сьют нельзя «направить» на бинарь как есть: сервер он поднимает в своём процессе (`server.make_server`), трогает внутренности хаба (`hub.create/busy/controllers`) и подменяет модули через monkeypatch; хука `FREEHAND_BIN` нет. Решение: браузерные тесты, их conftest и фикстуры копируются в `testdata/browser/` (тела тестов — как можно ближе к дословным), меняется только обвязка: пакет-прослойка `testdata/browser/shim/freehand` с теми же именами (`server.make_server` запускает `$FREEHAND_BIN web --port 0 --no-open --json` с изолированным `FREEHAND_HOME` и читает url/token; `hub.*` — через HTTP API; `session.save_setting/load_settings/set_trust` — файлы `FREEHAND_HOME`); фейковые провайдеры — через `api_base` в config.json. Тесты, которым нужна подмена внутренностей процесса, помечаются `inprocess` и пропускаются при `FREEHAND_BIN` с явной причиной (счётчик в отчёте). Отвергнуто: (а) правка эталона — эталон только для чтения; (б) переписать сьют на Go с chromedp — теряется дословность проверок, сьют перестаёт быть независимым щитом.
3. **Совместимость.** Каталог `testdata/py013/` с реальными сессиями и конфигами, созданными Python-версией.

## 5. Профиль `local-engine`, OutputFilter, Swarm

### 5.1 Отвергнутые альтернативы
**A. Append-only для всех профилей.** Ломает ключевую механику (модель управляет контекстом через `transcript.json`) для облачных моделей, где префикс-кэш провайдера и так дешёвый, а A3/A4 перестают быть проверяемыми. Профиль локализует изменение.

**B. «Мягкий» append-only: разрешить модели правки, но только хвоста.** Любая правка хвоста всё равно инвалидирует кэш с места правки, а граница «хвоста» размыта; модель 35B будет регулярно ломать формат. Чекпоинт даёт один явный и редкий сброс вместо постоянных мелких.

**C. Обрезка 40 + 80 строк.** Выкидывает середину, где обычно стоит первая ошибка компилятора или упавший тест. Заменено приоритетной обрезкой по паттернам ошибок.

**D. Swarm в одном рабочем дереве.** 16 агентов, пишущих в один каталог, гарантированно конфликтуют (сборка, git index, одновременные правки). Worktree на агента стоит дисковых операций, но делает агентов независимыми.

**E. Swarm как отдельный процесс на агента.** Проще изоляция, но теряется общий `http.Client` (пул соединений к движку) и единая отмена; горутины + актор на сессию уже есть в дизайне (I2).

### 5.2 Решение
```go
// internal/agent
type Profile struct {
    Name         string // "cloud" | "local-engine"
    AppendOnly   bool   // не читать правки transcript.json
    StaticPrompt bool   // шаблон prompt-local.md без подстановок
    Checkpoint   *CheckpointPolicy // nil в облаке
    Filter       tool.FilterConfig
    TrainLog     bool
}

// internal/provider — Chat получает поле запроса и коды движка
type Request struct { /* … */ LoraAdapter string }      // → "lora_adapter" omitempty
var ErrKVExhausted   // 507: ретраится бэкоффом, затем агент делает чекпоинт
var ErrNoAdapter     // 404 при заданном lora_adapter: без ретраев

// internal/tool
type OutputFilter interface { Filter(ctx context.Context, out []byte) (Result, error) }
// Chain{Clean{}, Priority{Limit, Patterns, Context}, External{Cmd, Timeout}}

// internal/swarm
type Prefix struct { Items transcript.Items; SHA string } // заморожен после Build()
type Swarm struct { Prefix *Prefix; Max int; Client *http.Client; Workers []*session.Session }
```

**Поток хода в `local-engine`:** как §2.2, но шаг 2 и 8 (`reloadIfEdited`) пропускаются; после шага 9 проверка `usage.input_tokens ≥ ratio × window` → чекпоинт. Чекпоинт = запрос с добавленным фиксированным сообщением «summarize state» → ответ → архив `transcript.<n>.json` → новая цепочка `Prefix.Items + [summary]`.

**Инварианты профиля:**
- **L1.** Для любых ходов N < M одной цепочки: `items_N` — префикс `items_M` (сравнение по байтам `RawMessage`).
- **L2.** System-промпт и `Prefix.Items` не содержат значений, зависящих от времени, id сессии или пути к сессии; проверяется тестом на двух сессиях в разных каталогах.
- **L3.** Swarm-агент владеет только своим worktree; общий репозиторий не меняется до ручного слияния.
- **L4.** OutputFilter никогда не теряет полный вывод: файл записывается до фильтрации; сбой фильтра → fallback на предыдущий шаг конвейера.

### 5.3 Риски
| # | Риск | Перехват |
|---|---|---|
| R14 | В `context_block` (environment) есть динамика (дата, ветка git, список файлов) → префикс Swarm расходится | L2 + тест; динамику переносим в сообщение подзадачи |
| R15 | Токенизация: побайтно одинаковый JSON ≠ одинаковые токены, если движок применяет chat-template с датой | вне контроля харнесса; фиксируем в README движка-контракта, тест A11 проверяет байты |
| R16 | Сводка чекпоинта плохого качества → агент теряет состояние | шаблон сводки с обязательными разделами (цель, сделано, файлы, следующий шаг); ограничение длины; сырые цепочки сохраняются |
| R17 | Паттерны ошибок дают ложные срабатывания («0 errors») → обрезка неэффективна | паттерны настраиваемы; лимит на долю приоритетных строк, сверх — схлопывание с сохранением первых/последних |
| R18 | 16 worktree на большом репо — диск и время | `git worktree add` использует общий object store; лимит `max_parallel`; очистка `freehand gc` |
| R19 | 507 в цикле (чекпоинт не помогает) | после чекпоинта 507 повторяется → ход завершается ошибкой `kv_exhausted`, без бесконечного цикла |
| R20 | pwsh: другой синтаксис завершения дерева процессов не нужен (Job Object общий), но кодировка вывода UTF-16/OEM | запуск `pwsh -NoProfile -NonInteractive -Command` с `[Console]::OutputEncoding=UTF8` |
| R21 | В append-only восстановление после отказа API (strip images/reasoning, дорисовка tool-результатов, откат к last_good) переписывает уже отправленную историю — нарушение L1 на пути ошибки | **Закрыт.** При `AppendOnly` такие ошибки не чинятся переписыванием: `recover` делает чекпоинт (архив цепочки, новая цепочка = system + Prefix + сводка) и повторяет вызов; второй такой отказ подряд → `error` без цикла. Откат к last_good недостижим: правки модели не читаются. Тесты `TestAppendOnlyErrorCheckpoint*` |

## 6. Executor: `local` и `wsl` + bwrap

### 6.1 Отвергнутые альтернативы
- **Docker/Podman.** Дополнительная прослойка (демон, образы, Docker Desktop на Windows) при уже имеющемся WSL2. Снят решением владельца.
- **Отдельный дистрибутив на агента (`wsl --import`).** ~200+ МБ на каждый из 16; надёжно убить всё, что запустил агент, можно только `wsl --terminate <distro>` (рестарт дистрибутива, секунды); `/mnt/c` отключается через `wsl.conf` + перезапуск. Тяжелее и медленнее отменяется, чем bwrap.
- **WSL без песочницы, только `cd` в worktree.** Агент видит весь `/mnt/c` и соседние worktree — изоляции нет; оставлено только как отладочный режим `wsl.sandbox: false`.
- **Windows Sandbox.** Одна инстанция на машину — несовместимо со Swarm.

### 6.2 Решение
```go
// internal/tool
type Executor interface {
    // Start prepares the environment for one session (checks, paths). Errors here fail the session early.
    Start(ctx context.Context, s SessionEnv) error
    // Exec runs one command; output streams into outFile; ctx/timeout kill the whole tree.
    Exec(ctx context.Context, cmd string, timeout time.Duration, outFile string) (exit int, killed bool, err error)
    Describe() ShellInfo // shell name for the tool description
    Close() error
}
// local:  proc.Start + Job Object/pgid (как сейчас) + shell auto (W.1)
// wsl:    internal/sandbox
```
**Запуск в `wsl`:**
```
wsl.exe -d <distro> --cd / -e bwrap
  --die-with-parent --unshare-pid --unshare-ipc --unshare-uts [--unshare-net]
  --ro-bind /usr /usr --ro-bind /etc /etc --symlink usr/bin /bin --symlink usr/lib /lib ...
  --proc /proc --dev /dev --tmpfs /tmp --tmpfs /home
  --bind <worktree-in-wsl> /work --chdir /work
  --setenv FREEHAND_RUN <id> --info-fd 3
  bash -lc '<cmd>'
```
- Путь worktree Windows → WSL: `A:\x` → `/mnt/a/x` (только для bind-источника; сам `/mnt` внутрь не монтируется).
- **Убийство:** `--info-fd` даёт PID дочернего процесса (PID 1 в новом PID-пространстве) → сохраняем; при отмене/таймауте: `wsl.exe -d <distro> -e kill -KILL <pid>` (смерть PID 1 убивает всё пространство) **и** kill Job Object на стороне Windows (`wsl.exe`). Резервно: `pkill -KILL -f FREEHAND_RUN=<id>`.
- Переиспользование: одна команда = одна песочница (bwrap стартует за ~десятки мс), состояние между командами — только в `/work` (и `/tmp` не сохраняется — фиксируется в описании инструмента).

### 6.3 Инварианты
- **X1.** Харнесс никогда не исполняет команды агента вне выбранного Executor.
- **X2.** В `wsl`+sandbox внутри песочницы нет путей хоста, кроме worktree агента.
- **X3.** После отмены/таймаута в дистрибутиве не остаётся процессов с меткой запуска.

### 6.4 Риски
| # | Риск | Перехват |
|---|---|---|
| R22 | Worktree на диске Windows (`/mnt/a`, 9p) — медленный ввод-вывод (сборки, `node_modules`) | опция `wsl.worktree_root` в ФС дистрибутива (`~/.freehand/worktrees`); хост обращается через `\\wsl.localhost\<distro>\…` (`sandbox.WorktreeRoot`); по умолчанию — Windows-диск (простота). Подключено (F-2): `freehand swarm` в режиме worktree при `"executor": "wsl"` кладёт worktree в `<root>/<repo>-swarm/<run>` (`true` → `~/.freehand/worktrees`, строка → путь Linux; без `executor: wsl` — отказ до старта) и передаёт агентам `executor`/`wsl`; worktree web-сессий — по-прежнему в `~/.freehand/worktrees` на хосте. Замер H.8 (300 файлов, git): в песочнице /mnt 10.6 с против 45 мс в ФС дистрибутива; со стороны харнесса диск 130 мс против 492 мс по `\\wsl.localhost` |
| R23 | Смерть `wsl.exe` не доставляет сигнал в Linux → сироты | X3: явный `kill` по PID из `--info-fd` + `pkill` по метке; тест A19 |
| R24 | Нет `bwrap`/userns (старое ядро, политика AppArmor Ubuntu 24.04+ `kernel.apparmor_restrict_unprivileged_userns`) | проверка в `Start`: пробный `bwrap --unshare-user true`; ошибка с подсказкой (профиль AppArmor для bwrap) |
| R25 | Кодировки/CRLF между Windows и WSL, пути с пробелами и не-ASCII | аргументы передаются через `wsl.exe -e` без shell-интерполяции на стороне Windows; тест с кириллицей в пути |
| R26 | W.1: синтаксис PowerShell 5.1 ≠ bash, модель пишет bash-команды | описание инструмента явно называет шелл и версию; A17 |
| R27 | Первый вызов `wsl.exe` при остановленной VM — холодный старт 2–5 с | `Start` прогревает дистрибутив при открытии сессии |

### 6.5 Корректировка по факту (RCA X.2 / R28)
**Что произошло:** A19 (16 песочниц) → ~70 сессий `wsl.exe` и ~30 принудительных kill клиентов `wsl.exe` за минуту → служба WSL ушла в `E_UNEXPECTED` до перезапуска. Схема «один `wsl.exe` на команду + kill клиента» несовместима со Swarm.
**Новая схема:** один долгоживущий процесс-хост на дистрибутив внутри WSL — тот же бинарник, собранный под linux (`freehand sandbox-host`), запускается одним `wsl.exe` и общается с харнессом по stdin/stdout (JSON-строки: exec / output-chunk / exit / kill). Хост сам запускает `bwrap`, сам убивает PID 1 песочницы локальным сигналом, сам сканирует метки. Со стороны Windows:
- ровно один `wsl.exe` на дистрибутив на процесс харнесса (не на команду, не на агента);
- `wsl.exe` никогда не убивается принудительно в штатном режиме, только при завершении харнесса;
- семафор на число одновременных песочниц (`wsl.max_parallel`, по умолчанию 16).
**Отвергнуто:** семафор без хоста (снижает частоту, но kill клиента остаётся); `wsl --import` (откат из task.md — оставлен, если хост тоже нестабилен).
**Риск R28:** падение хоста → все песочницы мертвы, харнесс перезапускает хост один раз и завершает текущие команды ошибкой; тест на падение хоста.

## 7. Workspace: `worktree` и `vg`

### 7.1 Отвергнутые альтернативы
1. **Импорт пакетов Virtual Git как библиотеки.** Отвергнуто: всё в `internal/` чужого модуля, 165 тыс. строк, свои БД; копирование = дописывание заново и расхождение версий.
2. **Только `vg`, убрать worktree.** Отвергнуто: `vg` — сервис, привязан к Unix и к настроенному стенду; чистая Windows и проект без сервера должны работать (A17).
3. **Обращение к HTTP API `vg.server/v1` напрямую.** Отвергнуто на этом этапе: CLI — тот контракт, которым пользуются агенты (навык `vg-agent`), он же несёт окружение и токен через обёртку; HTTP потребовал бы от харнесса хранить токены.

### 7.2 Решение
```go
type Workspace interface {
    Open(ctx, task Task) (Handle, error)   // каталог для агента; ErrNothing, ErrHeld
    Submit(ctx, h Handle, r Result) (Outcome, error) // Done | Fix{Diagnostics} | Stale
    Close(ctx, h Handle) error
    Note() string                          // фиксированная заметка для описания инструмента
}
```
- `internal/workspace`: `Worktree` (обёртка над текущим `swarm.AddWorktree`, Submit = no-op → Done) и `VG` (запуск `vg.run` + `vg …` через Executor, разбор JSON).
- Swarm и одиночная сессия получают `Workspace` из конфига; каталог из `Handle.Dir` становится Workdir (в `wsl` — bind в `/work`).
- Цикл сдачи в `vg`: после конца хода агента → `Submit`; `Fix` → диагностика добавляется обычным user-сообщением (append-only сохраняется), следующий ход; счётчик повторов.
- Снапшоты: хранилище уже отдельное от рабочего каталога (`StoreFor`) — проверить, что оно работает на каталоге без `.git`; иначе в режиме `vg` отключить с сообщением.

### 7.3 Инварианты
- **W1.** Смена режима не меняет запросы к модели, кроме фиксированной заметки `Note()`; префикс Swarm идентичен у всех агентов одного запуска.
- **W2.** В режиме `vg` харнесс не выполняет ни одной git-команды в каталоге агента и в основном репозитории.
- **W3.** Секреты обёртки не покидают процесс `vg`: харнесс не читает её окружение и вычищает из вывода значения переменных с именами `*TOKEN*`/`*KEY*`, если они ему известны.

### 7.4 Риски
| # | Риск | Мера |
|---|---|---|
| R29 | Контракт CLI `vg` изменится (пилот, быстро меняется) | разбор JSON по именам полей, неизвестные поля игнорируются; версия `vg` в `doctor`; тест-заглушка фиксирует ожидаемый контракт |
| R30 | Аренда истекает во время долгого хода | `--lease` из конфига; `relet: true` — норма; `STALE_LEASE` — стоп, работа не теряется (каталог остаётся) |
| R31 | Нет `.git` в черновике ломает workbench/снапшоты | W2 + явное отключение, тест на каталоге без git |
| R32 | Запуск `vg` из Windows-процесса: пути и окружение WSL | только через Executor `wsl`; отказ при `local` на Windows |
| R33 | Живой стенд пользователя: тестовая сдача создаёт реальные задачи/ревизии | автотесты только на заглушке; A26 — вручную и по согласию |

## 8. Готовность к нагрузке: корректировки по факту (F)
- **Хранилище снапшотов папки (F-3d).** Было: один индекс и HEAD хранилища на все сессии папки, каждый снимок — `add -A` + `commit` под исключительным замком; 16 ходов одной папки, начатых вместе, ждали друг друга (2 000 файлов: последний — 2.4 с, растёт с размером дерева). Стало: у сессии свой индекс (`<сессия>/.state/snapshots.index`, первый — копия индекса хранилища, который каждый снимок обновляет атомарно) и своя цепочка коммитов `refs/sessions/<сессия>` (`write-tree` + `commit-tree` + `update-ref`; HEAD хранилища не двигается); снимки и диффы (`Checkpoint`, `FinishLast`, `Finish`, `ChangesSince`, `Diff`) идут под общим (shared) замком хранилища, всё, что меняет файлы папки или смотрит чужие списки ради отката (`Undo`, `RestoreTo`, `Restore*`, `PreviewRestoreTo`, `Drop`), и создание хранилища — под исключительным (`home.WithSharedLock` / `WithLock`: flock LOCK_SH/LOCK_EX, LockFileEx). `gc --auto` — раз в 64 снимка сессии. Хранилище, сделанное прежней версией (общий индекс, коммиты на HEAD), читается как раньше. Цена: индекс на сессию (≈ 100 байт на файл папки).
- **Открытые сессии сервера (F-3a).** Сессия, которой никто не пользуется дольше `session_idle_close_min` (30 мин; нет хода, `!`-команды, очереди, подписчиков, терминалов), закрывается и открывается заново при следующем запросе; нумерация событий продолжается (`control.Options.Seq`), так что `Last-Event-ID` старого открытия даёт пропуск, а не чужие события.
- **Сообщения человека (F-3b).** `session.UserLog` дочитывает `journal.jsonl` с последней полной строки вместо полного разбора на каждое сообщение.
- **Вывод команды (F-1).** stdout/stderr `freehand` сериализованы: прогресс роя пишут горутины агентов.

## 9. Команды CLI, остававшиеся заглушками (Q.9)
- **trace** читает `calltrace.Read(calltrace.Dir(сессия))`; `--request N` — `Reader.Body` с отступом в один пробел (как прочий JSON харнесса). Своего формата сводки не вводим: строки по запросам, правка контекста печатается перед первым запросом следующего хода (правка хода t впервые уходит с ходом t+1).
- **skills** — `session.Skills`/`SkillDirs` с доверием `session.Trust`; это ровно то, что получает новая сессия, второй обход каталогов не пишем.
- **stats.** Рассматривалось: читать и журналы других агентов (Codex, Claude Code) для сравнения. Отвергнуто: это разбор чужих форматов, которые меняются без нас, вне области продукта; команда считает только сессии Freehand и говорит об этом в справке. Стоимость — та, что сессия записала в meta (`cost_usd`, если `cost_known` не false); пересчёт по таблице цен отвергнут — сессия уже считала по цене своего времени, а неизвестная цена показывается как «+ unpriced», а не угадывается.
- **update.** Рассматривалось: (а) звать пакетный менеджер, который установил программу; (б) переиспользовать `desktop.Updater` как есть; (в) общий пакет выпусков. (а) отвергнуто: бинарник ставится копированием, менеджера нет. (б) отвергнуто: пакет `desktop` тянет Wails (cgo на Linux) в CLI, а релизная сборка CLI — `CGO_ENABLED=0`. Выбрано (в): `internal/release` без зависимостей — тип выпуска, `Latest`/semver, получение списка, проверка адреса файла (только из загрузок этого репозитория), чтение строки суммы и скачивание с проверкой хеша; `desktop` использует его же (SHA-512 для установщиков), CLI — SHA-256 из `SHA256SUMS`, который пишет `make release`. Замена: файл скачивается рядом с исполняемым (`.new`), проверяется, затем на Unix — `rename` поверх; на Windows запущенный exe переименовывается в `.old` (удалить его нельзя, пока он работает; удаляется при следующем обновлении), новый ставится на его место, при сбое старый возвращается. Канал — только стабильные выпуски. Адрес API и путь исполняемого файла — переменные пакета, тесты подставляют httptest и временный каталог; ключа конфига нет (зеркала не нужны).
- **check.** Прогон агента во временном каталоге (`prompt.md`, `task.md` с блоком контекста рабочей папки без проекта, `config.json` = `session.NewConfig` + модель, усилие, `max_turns: 6`, рабочая папка с `check_token.txt`), как у `-p`, но не через `session.Create`: проверка не должна оставлять сессию в списке. Рассматривалось: отдельная проверка возврата зашифрованного рассуждения двумя прямыми вызовами для входа ChatGPT. Отвергнуто: второй запрос того же прогона уже несёт элементы рассуждения обратно, и строка «multi-turn … accepted» проверяет это на любом провайдере без второго, особого HTTP-клиента. Copilot в этой сборке не поддерживается — `check` говорит это и выходит с 1.
- **sessions export --html** — уже существующий `export.HTML` (тот же, что у веб-интерфейса); своего рендера в CLI нет.
