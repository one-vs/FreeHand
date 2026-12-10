# Q.7 — браузерный приёмочный сьют (A6) и golden-сценарии на закоммиченном коде

## Что проверено

- Коммит: `4107f529b1a77bf398d63a50f1ec36f008573cf1` (HEAD ветки `go` на момент экспорта).
- Рабочее дерево не использовалось (его правят другие агенты): `git archive 4107f52 | tar -x -C <scratch>/q7/src`,
  сборка там же: `go build -o <scratch>/q7/freehand.exe ./cmd/freehand`.
- pytest 9.2.0 в venv в scratch (Python 3.13.15), Chrome 158.0.8127.108 headless, `--no-open` (его ставит прослойка).

Команды:

```
# testdata/browser из экспортированной копии
FREEHAND_BIN=<scratch>\q7\freehand.exe
FREEHAND_CHROME=C:\Program Files\Google\Chrome\Application\chrome.exe
python -m pytest --suite=browser --require-browser -p no:cacheprovider -rfEs

# экспортированная копия
go test -count=1 ./internal/agent -run Golden
```

## Результат

| Проверка | Результат |
|---|---|
| A6, полный прогон | **6 failed, 35 passed, 5 skipped** (`inprocess`, как раньше), 6 deselected; 600,7 с (раньше 245 с) |
| A6, повтор 6 упавших | 4 passed, 2 failed (`up_and_down…`, `a_failed_turn…`); 274 с |
| Golden (`TestGolden`, 16 сценариев) | ok, 4,9 с |
| Процессы | после прогонов новых chrome/freehand нет (сверено со списком PID до запуска) |

Упавшие в полном прогоне (все — `wait_for` по таймауту, JS-ошибок нет):

1. `test_web_e2e.py::test_web_e2e_up_and_down_go_through_sent_messages_and_back_to_the_draft` (ждёт в test_web_e2e.py:753)
2. `test_web_e2e.py::test_web_e2e_a_failed_turn_is_tried_again_with_the_same_message` (:886)
3. `test_web_e2e.py::test_web_e2e_find_in_the_conversation_opens_folded_work_and_the_sidebar_searches_conversations` (:906)
4. `test_web_e2e.py::test_web_e2e_the_composer_does_not_lose_or_misread_what_the_person_does` (:962)
5. `test_web_e2e_more.py::test_overview_changes_follow_a_running_turn_and_an_undo` (:234)
6. `test_web_e2e_more.py::test_try_again_sends_the_images_of_the_message_again` (:402)

## RCA: шесть таймаутов

- Ожидалось: ход с фейковым ответом заканчивается (`!view.state.busy`) за единицы секунд, ожидание —
  15 с (`CDPPage.wait_for`, test_web_e2e.py:157) или 20 с.
- Произошло: ответ модели приходит сразу, но ход остаётся `busy` дольше таймаута. Журнал сессии
  `up_and_down` (`log/journal.jsonl`): `assistant "two"` записан, записи `changes` за ход 2 нет до остановки сервера;
  в `a_failed_turn`: `turn_end error` → `changes` через **6,5 с** → `rewind` через 12,8 с, повтор хода не успел.
  Надпись «Connection interrupted — reconnecting…» на скриншотах — следствие `httpd.shutdown()` в `finally`
  теста до снимка, не причина.
- Гипотезы и проверки:
  1. *Регрессия в коде за ~25 коммитов* (idle-close, `image_max_bytes`, 404 при удалении, `Context` во время хода,
     A50 — чтение файлов состояния на Windows). Проверка: тот же тест с бинарём из `68d1fe7` (коммит, на котором
     записан зелёный A6 «245 с»), тесты и `web/` между `68d1fe7` и `4107f52` не менялись → **тоже FAIL** тем же
     таймаутом. Безбраузерный повтор сценария (два хода через HTTP + SSE, скрипт в scratch) на обоих бинарях:
     `68d1fe7` — ход 1 4,2 с, ход 2 7,9 с; `4107f52` — 3,8 с и 8,5 с. Время уходит на чекпоинты снапшотов
     (git-процессы) до `model_call` и после ответа до `changes`; разницы между версиями нет. Отвергнута.
  2. *Нагрузка машины.* Загрузка CPU во время прогонов 78–99 %: чужой процесс обучения
     (`A:\DEV\ext\venv-ref\Scripts\python.exe …engram_train.py`, запущен 16:20) плюс параллельные агенты. Запуск
     процесса дорог: `git --version` ×10 = 2,1 с (≈210 мс на вызов). Чекпоинт состоит из нескольких git-вызовов,
     поэтому ход растягивается до 8–15+ с. Подтверждено: при повторе 4 из 6 упавших прошли, полный прогон занял
     600 с против 245 с. **Причина — окружение (перегруженный CPU), не продукт и не ожидания тестов.**
- Усиливающий фактор (был и раньше): фикстура `isolated_home` (conftest.py:124) кладёт `FREEHAND_HOME` в
  `tmp_path`, а сервер запускается с `cwd=tmp_path` (`_serve_page`, test_web_e2e.py:699-700) — каждый чекпоинт
  снимает и собственное состояние сервера (`freehand-home/…`, «49 files changed» на скриншоте), что удлиняет его.

Новое поведение из списка (idle-close, `defaults.models` объект, `image_max_bytes`, 404 при удалении, отказ `Context`
во время хода) ни один браузерный тест не уронило; падения от него не наблюдались.

## Предлагаемое (не сделано, продукт не менялся)

1. Повторить A6 на ненагруженной машине (без фонового обучения) — ожидаемо 41/5/0.
2. Минимальная правка тестов против флаков под нагрузкой: держать `FREEHAND_HOME` вне `cwd` сессии
   (например, `tmp_path_factory.mktemp("home")` в `isolated_home`, conftest.py:124-127), чтобы чекпоинт не
   снимал файлы сервера; и/или поднять таймаут ожиданий конца хода (test_web_e2e.py:157, 15 с) до 30–45 с.
