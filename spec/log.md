# log.md — журнал гипотез и RCA

## 0.1 / 0.3 Каркас + embed web
Гипотеза: новый модуль, web/ встраивается через go:embed; тест сверяет sha с upstream. Смежного кода нет — сломать нечего.
Результат: vet ок; staticcheck упал.
RCA: ожидалось — чистый прогон; произошло — «export data version 5 > max 2»; причина — бинарник staticcheck собран старым Go и не читает пакеты Go 1.27 (дефект инструмента, не кода). Фикс: `go install honnef.co/go/tools/cmd/staticcheck@latest`. После — всё зелёное.
Корректировка по ходу: тест web сверяет наличие ключевых ассетов, а не внешний каталог (код не ссылается на сторонние проекты).

## 0.2 Golden-фикстуры
Гипотеза: генератор gen/record.py импортирует tests/fakes.py и fake_providers.py из эталона, гоняет Agent in-process на 10 сценариях (×3 формата для simple/bash), пишет запросы/ответы/файлы сессии; нормализация масками времени, id, путей, портов.
Риск: на win32 нет fcntl/killpg и bash = Git Bash → сначала пробуем нативно, при сбое — WSL (Ubuntu-26.04 есть, uv там нет).

## 1.1 internal/home
Гипотеза: раскладка $FREEHAND_HOME (пусто → ~/.freehand), атомарная запись tmp+fsync+rename и блокировка через flock/LockFileEx не зависят от другого кода; config.lock совместим с flock на unix. Риск — переименование поверх открытого файла на Windows (MoveFileEx REPLACE_EXISTING падает, если файл открыт без FILE_SHARE_DELETE); проверю тестом с убийством процесса во время записи и гонкой двух процессов за lock.

## 1.4 internal/proc
Гипотеза: новый пакет без зависимостей от других internal/*; POSIX — Setpgid + kill(-pgid,SIGKILL), Windows — процесс стартует с CREATE_SUSPENDED, назначается в Job Object (KILL_ON_JOB_CLOSE) по хэндлу из OpenProcess(pid), затем NtResumeProcess — гонки «внук родился до назначения» нет. При нормальном завершении флаг KILL_ON_JOB_CLOSE снимается перед закрытием job, чтобы фоновые процессы жили как на POSIX. Поиск bash: POSIX bash→sh; Windows Git Bash (через git.exe/ProgramFiles, System32\bash.exe пропускаем) → wsl.exe -e bash → ошибка. Смежные пакеты не затрагиваются.

## 1.5 internal/tool
Гипотеза: Bash(ctx, req) пишет «$ cmd\n» и вывод процесса прямо в файл (дескриптор отдаётся дочернему процессу, в память ничего не копируется), затем читает ≤ 4 МБ (head 2 МБ + маркер + tail 2 МБ), режет посередине по символам до 40000; тексты сообщений совпадают с эталоном. Фильтр env и хуки — чистые функции/подпроцессы без общего состояния; зависят только от internal/proc. Других пакетов не касается.
Результат: тесты home зелёные (lock между процессами через re-exec, 4×40 инкрементов без потерь, kill во время записи 4 МБ — файл целый, FormatJSON побайтово совпадает с эталонами в обоих режимах ensure_ascii).
RCA (окружение): ожидалось — `go test -race` проходит; произошло — «-race requires cgo», затем «gcc not found»; причина — на dev-боксе Windows нет C-компилятора, race-детектор требует cgo. Код ни при чём; тесты гоняю без -race здесь, -race — на CI/Linux.
Решение: общий форматтер JSON (indent=1, ключи в исходном порядке, литералы чисел как есть) живёт в home (FormatJSON/WriteJSON), т.к. и config, и transcript пишут файлы этим форматом.
RCA (повторяемость): ожидалось — два прогона идентичны после нормализации; произошло — в compaction_* различаются имя архива и поле `archive` в journal; причина — эталон именует архив `compaction-<turn:04d>-<uuid4().hex[:8]>.json` (agent.py:1471), суффикс случайный. Фикс: маска `compaction-NNNN-<RAND8>.json` в имени файла и в тексте; сам суффикс — недетерминированное поле, сравнивать нельзя.
Также: первый «чистый» diff был ложным — Git Bash переписал `/tmp/...` в Windows-путь, сравнивались не те каталоги; дальше — MSYS_NO_PATHCONV=1.

## 1.2 internal/config
Гипотеза: config.json хранится как сырой JSON-объект (gjson/sjson), поэтому неизвестные ключи и их порядок сохраняются, а запись через home.WriteJSON даёт те же байты, что и эталон (indent=1, ensure_ascii=False; session config — ensure_ascii=True). Порядок ключей при pop/update/setdefault совпадёт, если Set на новом ключе дописывает в конец, а Delete удаляет на месте. Риск — экранирование ключей в путях sjson и генерируемые id connections (делаю генератор подменяемым).
Результат: 17 каталогов (10 сценариев; simple/bash/compaction × 3 формата), генератор testdata/golden/gen/record.py, на win32 перезапускается в WSL (killpg, bash -lc). Два прогона подряд → `diff -r` пуст. Доп. нормализация: USER/LOGNAME=golden (описание bash-тула содержит имя пользователя). Исключений нет.
RCA (1.5, TestBashHugeOutputMemory): ожидалось — в тексте маркер «bytes omitted here»; произошло — его нет; причина — ошибка в самом тесте: маркер head/tail стоит в середине и затем вырезается усечением до 40000 символов (так же и в эталоне). Проверяем маркер в файле-выводе не через Text, а через Chars (= 4 МБ + маркер) и хвост «[exit 0, …]».
RCA (повтор): ожидалось Chars = 4 000 000 + маркер; произошло — на 51 меньше; причина — тест не учёл, что строка «$ cmd\n» лежит в head-части файла и отрезается после чтения (поведение эталона). Код верен, правится ожидание теста.
Замер 1.5 (не дефект): первый долгий дочерний процесс на Windows разово добавляет ~35 МБ working set тесту (sleep 2 без вывода даёт то же, 100 МБ/1 ГБ вывода после него — +0.1 МБ). Тест 1 ГБ делает прогрев sleep 1 и меряет прирост после. Также убраны лишние копии в readOutput/runeLen (было 46 МБ → 42 МБ до прогрева).
RCA: ожидалось — config.json эталона после чтения/записи Go равен побайтово; произошло — расхождение в settings.json/settings_switched.json, хотя default_config.json (записан write_bytes) совпал; причина — эталоны, записанные через Path.write_text (настройки пользователя, session config, session.json), на Windows получают CRLF (текстовый режим), а write_bytes (transcript, meta, defaults) — LF. Формат JSON совпадает, отличаются только переводы строк.
Решение: фикстуры приводятся к LF (так же пишут Linux/macOS); Go всегда пишет LF; чтение принимает CRLF — отдельный тест: CRLF-файл → чтение → запись → семантически равен. Отмечено как отличие.
RCA: ожидалось — SetDefaultProvider даёт байты эталона; произошло — у нового профиля порядок ключей config «provider, model, api_base, api_key_env» вместо «provider, api_base, api_key_env, model»; причина — SetDefaultProvider шёл через UpdateSettings, который после fn ещё раз вызывает SyncConnection и пересобирает config в порядке ConnectionSettings; эталонная смена провайдера синхронизацию после activate не делает. Фикс: SetDefaultProvider пишет под lock без повторного sync.
Результат: config зелёный — побайтовый round-trip фикстур, повтор правок (save_setting + materialize) и смены провайдера даёт байты эталона, пресеты/patterns сверены с фикстурами, CRLF читается.

## 1.3 internal/transcript
Гипотеза: Items как []json.RawMessage + home.WriteJSON дают тот же файл, что эталон, т.к. форматтер сохраняет порядок ключей и литералы чисел (I5); sha256 считается от записанных байтов, значит Python-файл → Load → Save не меняет sha (R2). Repair непарных вызовов через gjson/sjson по трём форматам должен совпасть с эталонными *.repaired.json побайтово.
Итог 1.4/1.5: vet (windows/linux/darwin), staticcheck (windows/linux/darwin) — чисто; go test зелёный на Windows (Git Bash): A5 KillTree (pid-ы мертвы через 2 с + снимок процессов + учёт job: ActiveProcesses=0), 1 ГБ вывода — прирост RSS 8 МБ. Job Object убивает внуков — откат на taskkill не понадобился (taskkill /T оставлен только как запасной путь, если процесс нельзя поместить в job). -race на этой машине недоступен (нет gcc для cgo) — прогон -race за CI linux/macos.
Результат: transcript зелёный с первого прогона — Python-фикстуры трёх форматов (исходные и починенные) Load→Save побайтово равны, sha не меняется (R2); PairCalls/OpenCalls совпадают с эталоном побайтово и идемпотентны; неизвестные поля/порядок/литералы чисел сохраняются (I5). Одно замечание staticcheck (S1011) исправлено. vet ./internal/..., staticcheck, GOOS=linux/darwin vet — чисто. -race не запускался (нет cgo/gcc на Windows-боксе, см. 1.1).

## Итог Фаз 0–1 (проверено оркестратором)
- `go vet`, `staticcheck` — чисто; GOOS=linux/darwin vet — чисто.
- `go test ./...` на Windows — зелёный; `go test -race ./...` в WSL (linux/amd64) — зелёный, включая POSIX-ветки kill-tree и flock.
- С первого раза: Job Object убивает внуков (откат task.md 1.4 не понадобился); round-trip транскриптов и конфигов байт-в-байт.
- Корректировки дизайна:
  1. `-race` недоступен на Windows-хосте без C-компилятора → гонки проверяются в WSL/CI.
  2. Форматтер JSON вынесен в `internal/home` (общий для config и transcript) — в design.md места не было.
  3. Line endings: всегда LF; CRLF-файлы читаются.
  4. Хуки получают список через запрос (`PreBash/PostBash`), чтение из конфига — задача агентного цикла (3.1).
  5. Валидация compaction — только типы; полная — в шаге 3.4.

## 2.6 internal/auth
Гипотеза: auth.json правится как сырой JSON (gjson/sjson: update на месте, новые ключи в конец, pop+set → в конец) и пишется home.FormatJSON(ascii=true)+"\n" через WriteSecret, поэтому байты совпадут с эталоном (`json.dumps(indent=1)`), если float `expires_at` печатать как Python repr. Refresh под home.Lock(auth.lock) с перечитыванием файла внутри lock исключит двойную ротацию refresh-токена между процессами. Google ADC: authorized_user (refresh_token), service_account (JWT RS256) и metadata-сервер на stdlib.

## 2.1 internal/provider: интерфейс, SSE, ретраи
Гипотеза: пакет зависит только от transcript/config/gjson/sjson; политика ретраев (request_max_retries для 5xx/сети до ответа, stream_max_retries для обрыва стрима/ошибок в стриме/429 с Retry-After, безлимитные паузы при потере сети) живёт в provider.Call, агенту остаются только хуки (OnRetry, Credentials, OnSend). Idle-timeout — сторож, сбрасываемый на каждом Read тела, отмена — через ctx запроса. Смежные пакеты не меняются.

## 2.2 openai-chat
Гипотеза: тело собирается из сырых items через gjson/sjson (I5), порядок ключей как в эталоне; host-ветки (effort/reasoning/mistral ids/openrouter cache) — чистые функции от (host, slug). Golden: тело запроса N, построенное из префикса transcript.json длины len(messages)-1, JSON-эквивалентно requests/NNN.json, а Digest ответа N совпадает со следующими items transcript.

## 2.3 openai-responses (SSE)
Гипотеза: тело = items без id у message/reasoning/function_call и без reasoning без encrypted_content; события стрима собираются аккумулятором, который WS-отправитель (2.4) сможет кормить кадрами. Golden как в 2.2, префикс длины len(input).
RCA: ожидалось — Go-запись auth.json побайтово равна фикстуре; произошло — различие при одинаковом тексте; причина — эталон пишет auth.json через os.fdopen(fd, "w") в текстовом режиме, на Windows это CRLF (как в 1.2; первая проверка `grep -c $'\r'` в Git Bash дала ложный 0). Решение то же, что в 1.2: gen.py приводит фикстуры к LF, Go пишет LF.
RCA (-race, TestRefreshRaceProcesses): ожидалось — чисто; произошло — DATA RACE в fake-сервере на f.refreshToken; причина — ошибка теста: хелпер signedIn пишет поле fake-сервера без мьютекса, а HTTP-запросы идут из дочерних процессов, так что happens-before между тестовой горутиной и обработчиком нет. Код auth не затронут; записи в fake обёрнуты в f.mu.
Результат: auth зелёный — 6 фикстур (login/refresh/apikey/apikey_removed/logout/apikey_fresh, gen.py) воспроизводятся побайтово той же цепочкой правок и round-trip; PKCE-вход против fake OAuth (httptest), --no-browser, проверка state, ошибки callback, terminal/temporary ошибки refresh, logout с ретраями, гонка refresh двумя процессами (re-exec) — один refresh, оба получают новый токен. Google ADC без библиотеки: authorized_user, service_account (JWT RS256), metadata-сервер. vet/staticcheck (кроме чужого internal/provider в процессе правки) чисто; -race в WSL зелёный.
Отличия: lock auth.lock берётся и на Windows и также вокруг записи login/logout; external_account/impersonated ADC не поддержаны (NeedLogin с пояснением); 5xx от Google — временная ошибка.
RCA (2.3, golden image_responses): ожидалось — items, полученные Digest ответа 1, лежат в transcript.json сразу после префикса запроса 1; произошло — на этом месте стоит user-message с input_image; причина — не в провайдере: модель в этом же ходе дописала item в transcript.json через bash, и агент при mid-turn reload ставит items хода после отредактированных (design §2.2 п. 8), т.е. итоговый transcript не является append-only записью запросов. Тело запроса 1 и 2 при этом совпало. Фикс теста: image_responses — в списке «transcript переписан» (запросы строятся из собственных items, Digest с transcript не сравнивается) вместе с transcript_edit/api_error/compaction, с причиной в коде.
RCA (2.1, TestStreamFailure): ожидалось — error-событие «No tool output found…» при EditedPending не ретраится; произошло — ретрай и успех; причина — ошибка в тесте: код `invalid_prompt` не входит в (validation_error, invalid_request_error), а именно по ним отказ истории распознаётся (как в эталоне). Тест переведён на `validation_error` + проверка, что без EditedPending тот же отказ ретраится.
Результат 2.1–2.3: `go vet ./...`, `staticcheck ./...`, `go test ./internal/provider/...` — зелёные; `go test -race` в WSL — зелёный. Golden: 12 HTTP-сценариев (*_responses, *_chat), все 21 тело запроса совпали с requests/NNN.json даже с учётом порядка ключей (сравнение строже требуемого), путь и заголовки (content-type, user-agent, authorization по маске) совпали; Digest каждого 200-ответа = следующие items transcript.json (кроме сценариев, где transcript переписан, — см. RCA выше); usage/status/model = записи model_call в journal. Ветки хостов Chat: таблица 1152 случаев (api_base × model × effort) и 5 тел запросов (DeepSeek fill, Mistral ids/«Done.», OpenRouter cache_control + request_extra, accounts, send_reasoning off) — ожидания сняты с эталонной реализации в testdata/chat_*.json пакета.
Изменения интерфейса против design §2.1:
1. `Digest(resp, keepReasoning bool)` — config keep_reasoning_items.
2. `Call` возвращает `*Response` (Output raw, Usage, Status, Incomplete, Refusal raw, Model, Steered, Raw, Transport, Latency); ошибка — `*ModelError` (Status/Body/Code/RetriedFor + RejectsTranscriptEdit/ContextFull) либо ctx.Err() либо ErrNeedLogin.
3. Ретраи живут в provider (request_max_retries / stream_max_retries / безлимитное ожидание сети / retry_budget_s); агент видит их через `Hooks.OnRetry` (может прервать), авторизацию даёт `Hooks.Credentials(ctx, force)`, тело для calltrace — `Hooks.OnSend`. Sleep/Delay подменяемы (виртуальное время в тестах).
4. `Format()` добавлен; классификаторы ошибок (Overflow, ImageInputError, ErrorDetail, ErrorCode, NonRetryable) — экспортированы для агентного цикла.
Не сделано здесь (по плану): WS-транспорт и fallback WS→HTTP после исчерпания stream-ретраев (2.4), Anthropic (2.5). user/note/tool_result/strip_images/strip_reasoning — частично в internal/transcript, остальное — задача 3.x.
