<p align="center">
  <img src="./assets/brand/shelfy-readme-header.svg" alt="Shelfy: Telegram-бот для учёта сроков годности" width="100%">
</p>

<h1 align="center">Shelfy</h1>

<p align="center">
  Личный Telegram-бот для учёта сроков годности с одной главной панелью и короткими временными карточками.
</p>

<p align="center">
  <img alt="Go" src="https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white">
  <img alt="PostgreSQL" src="https://img.shields.io/badge/PostgreSQL-state-4169E1?logo=postgresql&logoColor=white">
  <img alt="Docker Compose" src="https://img.shields.io/badge/Docker%20Compose-local%20runtime-2496ED?logo=docker&logoColor=white">
  <img alt="Telegram Bot API" src="https://img.shields.io/badge/Telegram-Bot%20API-26A5E4?logo=telegram&logoColor=white">
</p>

<p align="center">
  <a href="#зачем-shelfy">Зачем Shelfy</a> ·
  <a href="#быстрый-запуск">Быстрый запуск</a> ·
  <a href="#архитектура">Архитектура</a> ·
  <a href="#проверки">Проверки</a> ·
  <a href="#карта-репозитория">Карта репозитория</a>
</p>

## Зачем Shelfy

Shelfy помогает записать продукт, видеть срок годности и получить утреннее напоминание, когда требуется действие.

Главный экран — закреплённая панель Telegram. Обычный текст, голосовое сообщение и аудиофайл проходят через один сценарий: бот показывает временный черновик, пользователь подтверждает или исправляет название и дату, затем запись сохраняется.

| Возможность | Польза |
| --- | --- |
| Закреплённая панель | Постоянный вход к спискам, истекающим продуктам, статистике и настройкам. |
| Подтверждение черновика | Пользователь проверяет извлечённые данные до сохранения. |
| Текст и голос | Единый сценарий добавления для набранного текста, голосовых и аудиофайлов. |
| Локальное распознавание | `ffmpeg` и Vosk преобразуют русскую речь в текст внутри локального окружения. |
| Ограниченная роль модели | Ollama очищает шумный ввод; окончательный черновик проверяет детерминированный код. |
| E2E в Telegram | Продуктовые сценарии исполняются соседним тестовым инструментом. |

## Быстрый запуск

```bash
cp .env.example .env
```

Список команд:

```bash
make help
```

Локальному окружению нужны:

- заполненный `.env` с настройками Telegram и базы данных. Для отдельного файла настроек сервисов задай `SHELFY_ENV_FILE` в окружении;
- Ollama на хосте, доступный из Docker по `http://host.docker.internal:11434`;
- распакованная модель в `./models/vosk-model-small-ru-0.22`. [Архив Vosk](https://alphacephei.com/vosk/models/vosk-model-small-ru-0.22.zip).

После подготовки окружения запусти:

```bash
make setup
make dev
```

`make dev` проверяет конфигурацию Compose перед сборкой, затем запускает сервисы. Команда собирает общий образ `shelfy-runtime-base:vosk-lib-0.3.45-small-ru-0.22`, если его ещё нет. Чтобы отдельно подготовить образ, запусти `make runtime-base`. При изменении ASR-зависимостей или окружения используй `make runtime-base-rebuild`.

Если нужен другой тег базового образа, задай `SHELFY_RUNTIME_BASE_IMAGE` в `.env` или окружении. Compose и команды Make используют одно значение для сборки базы, приложения и production-подобного бенчмарка.

Для отдельного `make migrate` укажи `SHELFY_DATABASE_URL` в окружении. Токен бота нужен при запуске бота и его обработчиков.

## Архитектура

Shelfy состоит из Go-процессов и PostgreSQL:

| Процесс | Ответственность |
| --- | --- |
| `migrate` | Применяет SQL-миграции до запуска долгоживущих сервисов. |
| `telegram-api` | Принимает обновления Telegram, обрабатывает `/start`, callbacks панели и ставит задания в очередь. |
| `pipeline-worker` | Обрабатывает текст и аудио, создаёт сессии черновиков, применяет результат очистки. |
| `scheduler-worker` | Отправляет утренние дайджесты, выполняет очистку и предоставляет управляющие точки тестового окружения. |
| `postgres` | Хранит пользователей, продукты, черновики, задания, сообщения дайджестов, события разбора и виртуальное время. |

`telegram-api` обрабатывает полученную порцию параллельно по пользователям и по порядку у одного пользователя. Следующий вызов `getUpdates` подтверждает порцию после завершения обработчиков. При временной ошибке базы бот повторяет операцию перед разбором или запись основного задания с тем же ключом чата и сообщения. Подтверждение порции ждёт завершения этой записи. Если ошибку записи бот не повторяет, он фиксирует отказ по идентификатору обработки, заменяет индикацию предложением отправить сообщение снова и обрабатывает следующие обновления. После перезапуска Telegram может повторить ещё не подтверждённое обновление, поэтому уже отправленная индикация может появиться снова.

После суток без продвижения смещения бот запрашивает очередь без прежнего значения. К этому моменту старые обновления уже истекли, а после недели без обновлений Telegram может начать новую последовательность с меньшего ID. [Получение обновлений в Bot API](https://core.telegram.org/bots/api#getting-updates)

`app_clock` и управляющие точки тестового окружения позволяют проверять зависимое от времени поведение. Бизнес-логика использует те же хранилище, планировщик и Telegram-пути, что и бот.

## Проверки

Все пакетные тесты:

```bash
make test
```

Форматирование и lint:

```bash
make lint
```

После изменения схемы или запросов перегенерируй типизированный SQL:

```bash
make generate
```

Продуктовые E2E-материалы находятся здесь:

- [e2e/telegram/scenarios](e2e/telegram/scenarios) — сценарии взаимодействия;
- [e2e/telegram/date-cases.txt](e2e/telegram/date-cases.txt) — матрица фраз о продуктах и датах.

Исполнение, фикстуры, протоколы прогонов и общая оркестрация принадлежат соседнему `telegram-bot-e2e-test-tool`.

Пример запуска:

```bash
make -C ../telegram-bot-e2e-test-tool run-scenario \
  CHAT=@your_bot_username \
  SCENARIO="$PWD/e2e/telegram/scenarios/00-home-ready.jsonl examples/suite/03-text-fast-path-complete.jsonl"
```

Проверка матрицы дат:

```bash
make -C ../telegram-bot-e2e-test-tool run-text-matrix \
  CHAT=@your_bot_username \
  CASES="$PWD/e2e/telegram/date-cases.txt"
```

Локальная диагностика:

```bash
make e2e-last-failure
make e2e-trace-logs TRACE_ID=74ca98dc944f13f4
make e2e-trace-logs SCENARIO_LABEL=02-dashboard-navigation-and-settings
```

## Оценка разбора текста и голоса

Для продуктового бенчмарка:

```bash
make benchmark-ingest-smoke ARGS='-include voice -dataset-setup'
make benchmark-ingest-prod ARGS='-dataset-setup -emit-report'
```

Корпус находится рядом с пакетом в `internal/ingest/testdata/`, согласно соглашению Go. Подробности запуска, метрик и проверки результата — в [руководстве бенчмарка](docs/internal/ingest-benchmark.md).

## Карта репозитория

| Путь | Назначение |
| --- | --- |
| `cmd/telegram-api` | Основной процесс Telegram-бота. |
| `cmd/pipeline-worker` | Фоновая обработка текста и аудио. |
| `cmd/scheduler-worker` | Дайджесты и очистка. |
| `cmd/migrate` | Запуск миграций БД. |
| `cmd/vosk-transcribe` | Небольшая платформенная ASR-команда. |
| `cmd/ingest-benchmark` | Бенчмарк: окружение, оценка и отчёт разделены по файлам. |
| `cmd/e2e-triage` | Компактная диагностика сбоев E2E. |
| `internal/bot` | Telegram-интерфейс, callbacks, панель и черновики. |
| `internal/ingest` | Разбор текста и аудио, очистка, ASR и корпус бенчмарка. |
| `internal/scheduler` | Дайджесты, очистка и control API тестового окружения. |
| `internal/storage/postgres` | Запросы, сгенерированный `sqlc` и адаптеры хранения. |
| `assets/copy` | Рабочий каталог русских текстов. |
| `assets/asr` | Грамматики ASR. |
| `assets/brand` | Оформление GitHub и README. |
| `e2e/telegram` | Продуктовые сценарии и матрицы ввода. |
| `docs/internal` | Правила текстов, бенчмарка, настройки очистки и открытые задачи. |

## Сопровождение

- Рабочие тексты: [assets/copy/runtime.ru.yaml](assets/copy/runtime.ru.yaml).
- Метаданные текстов: [docs/internal/message-inventory.ru.yaml](docs/internal/message-inventory.ru.yaml). Это отдельная ответственность от рабочего каталога строк.
- Локальные артефакты создаются в `tmp/` и исключены из Git.
