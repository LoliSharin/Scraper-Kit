# Scraper Kit — Модульный парсер и монитор каталогов на Go

Сервис для автоматического сбора данных с сайтов, отслеживания новых позиций и падения цен с выгрузкой в Excel/CSV и уведомлениями в Telegram.

Спроектирован по принципу **Ports & Adapters**: транспортный слой, движок, хранилище, экспортеры и логика конкретных сайтов полностью изолированы друг от друга. Селекторы и цепочки фоллбэков вынесены во внешние **YAML-профили** с горячей перезагрузкой (`/reload` или `SIGHUP`) — сезонные редизайны сайтов можно чинить без пересборки Go-кода и перезапуска контейнера.

## Возможности

* **Два режима работы:**
  * `batch` — разовый сбор каталога и сохранение результата в `.xlsx` или `.csv` (с настраиваемыми колонками из `Attributes`).
  * `watch` — круглосуточный мониторинг по расписанию с фиксацией новых карточек, падения цен и изменений наличия.
* **Устойчивость к сбоям и редизайнам:**
  * **Пирамида извлечения данных (`internal/extractor`):** приоритет структурированных данных (`JSON-LD`) → цепочки запасных CSS-селекторов (`DOM`) → `regex_fallback` по тексту карточки.
  * **Внешние YAML-профили селекторов (`configs/sites/*.yaml`)** с горячей перезагрузкой без остановки сервиса (`/reload` в Telegram или сигнал `SIGHUP`).
  * **Адаптивный Rate Limiter (AIMD):** автоматически снижает скорость при `429` (с учётом `Retry-After`) и росте задержек, а затем плавно восстанавливает.
  * **Классификация ошибок и Circuit Breaker:** разделяет временные сбои (`5xx`/таймаут), перегрузку (`429`), SPA-страницы (эскалация `HTTP` → `Browser` после подключения браузерного модуля) и ограничения доступа (`401`/`403`/проверки) с мгновенной паузой источника и алертом.
  * **Quality Gate и Debug Dump:** при резкой поломке вёрстки (0 карточек или массовые пустые цены) не портит базу, сохраняет сырой HTML в `./data/debug/` и присылает алерт с указанием проблемного поля.
* **Хранение истории:** встроенная pure-Go база SQLite (`WAL`-режим, без CGO) хранит карточки, историю изменений цен, запуски и журнал событий.
* **Управление через Telegram:** алерты об изменениях и деградации вёрстки, команды `/status`, `/export`, `/pause`, `/reload`.

## Структура проекта

```text
cmd/scraper/           # Точка входа CLI (--config, --mode, --source, --dry-run, --limit)
configs/sites/         # Внешние YAML-профили селекторов (горячая перезагрузка)
internal/
  config/              # Загрузка config.yaml + .env и валидация
  domain/              # Модели (Item, Task, Event, ScraperError) и интерфейсы (ports)
  fetcher/             # HTTPFetcher, ProxyPool, AIMD RateLimiter, CircuitBreaker, Pipeline, browser.go (резерв)
  extractor/           # JSON-LD + DOM fallback-цепочки + regex-фоллбэк + hot-reload YAML
  engine/              # Worker Pool, Quality Gate, Debug Dump, Runner (batch/watch)
  storage/             # SQLite (WAL) с встроенными миграциями
  exporter/            # Выгрузка в XLSX и CSV
  notifier/            # Telegram Bot API (алерты, отправка файлов, команды)
  site/                # Реестр адаптеров (registry.go) и демо-адаптер (demo/)
migrations/            # SQL-миграции (вшиваются в бинарник через embed.FS)
```

## Быстрый запуск (локально на песочнице)

1. Скопируйте шаблоны конфигурации:
   ```bash
   cp .env.example .env
   cp config.example.yaml config.yaml
   ```

2. Проверьте работу на встроенной песочнице (`books.toscrape.com`) в режиме `--dry-run` (без записи в БД и Telegram, вывод JSON в консоль):
   ```bash
   go run ./cmd/scraper -config config.yaml -source demo -dry-run -limit 5
   ```

3. Запустите полноценный `batch`-сбор с сохранением в SQLite и выгрузкой `.xlsx` в `./data/exports/`:
   ```bash
   go run ./cmd/scraper -config config.yaml -mode batch
   ```

4. Запуск тестов (полностью офлайн, на локальном `httptest`-сервере):
   ```bash
   go test ./...
   ```

## Быстрый запуск (Docker)

1. Заполните `.env` (`TELEGRAM_TOKEN`, `TELEGRAM_CHAT_ID`, `DB_PATH`) и `config.yaml`.
2. Запустите контейнер:
   ```bash
   docker compose up -d --build
   ```

Полезные команды обслуживания:
```bash
docker compose logs -f
docker compose restart
docker compose down
```

Резервная копия данных делается копированием файла `./data/scraper.db`.

## Как добавить новый сайт

### Вариант 1: без написания Go-кода (через YAML-профиль)
Для стандартных каталогов достаточно:
1. Создать файл `configs/sites/my_site.yaml` по образцу `configs/sites/demo.yaml` (указать `card_selectors`, цепочки селекторов полей, `regex_fallback` и пагинацию).
2. Добавить блок в `sources:` файла `config.yaml` с `adapter: generic` и `profile: ./configs/sites/my_site.yaml`.
3. Проверить через `go run ./cmd/scraper -config config.yaml -source my_site -dry-run -limit 5`.

### Вариант 2: собственный Go-адаптер
Если сайту нужна нестандартная авторизация, работа с официальным API, cursor-пагинация или двухшаговый обход (список → карточка):
1. Создайте пакет `internal/site/<name>/` и реализуйте `domain.SiteAdapter` (можно обернуть готовый `extractor.Extractor`, чтобы сохранить поддержку YAML-профилей и `/reload`).
2. Зарегистрируйте фабрику в `internal/site/registry.go`.

### Подключение браузерного рендеринга (этап 2)
Файл `internal/fetcher/browser.go` зарезервирован для будущей реализации `domain.Fetcher` (например, на `chromedp` или `playwright-go`). После реализации достаточно зарегистрировать его в `backends` в `cmd/scraper/main.go` и добавить соответствующий режим в `fallback_fetchers` нужного источника в `config.yaml`.

## Команды Telegram-бота

* `/status` — время работы, количество карточек в базе по источникам и последние проходы.
* `/export [source]` — сформировать и прислать актуальный `.xlsx` файл в чат.
* `/pause` — поставить мониторинг на паузу или возобновить работу.
* `/reload` — горячая перезагрузка всех YAML-профилей селекторов и сброс открытых Circuit Breaker без перезапуска сервиса.
