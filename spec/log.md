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
