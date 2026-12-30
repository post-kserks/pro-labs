# CR-06 / R1 · явный отказ при запросе неподдерживаемого шифрования

30.12.2026, 16:25–16:28 МСК. Рабочее дерево check поверх 68a4d85, после пятого раунда Codex. Без переключения веток, публикации или доступа к рабочим данным. Среда Apple M4 / darwin-arm64, локальный Go.

## Воспроизведение

[Отрицательный прогон](before.log) реального бинарника сервера: четыре YAML-конфигурации (enabled=true; encrypt_catalog=true при disabled; encrypt_wal=true при disabled; enabled=true при default_scope=off) игнорировали требования и запускали сервер, открывали временную директорию данных и WAL. Сообщение health-check не указывало на ошибочную настройку. Все четыре регрессии упали; обычный disabled-режим успешно стартовал. Это не криптографическое исследование содержимого WAL: отсутствие подключения encryption к storage подтверждено кодом.

## Исправление и проверка

[Проверка конфигурации](../../../../server/cmd/vaultdb-server/encryption_runtime.go) вызывается из [main](../../../../server/cmd/vaultdb-server/main.go) до открытия хранилища, слушателей и health-check. Любой явный запрос enabled, encrypt_catalog или encrypt_wal отклоняется с диагностикой конкретного поля. Все три false по умолчанию сохраняют обычный режим; scope/key_source сами по себе не активируют шифрование.

[Регрессии](../../../../server/cmd/vaultdb-server/encryption_runtime_test.go) используют настоящий собранный сервер, временные каталоги и loopback-порты. [После](after-race.log): 5 подслучаев × 3, 4 отказа startup + 4 отказа health-check + 1 успешный обычный запуск в каждом повторе; также проверяется отсутствие создания data/. Harness запускается с race, дочерний бинарник обычной сборки. 3,897 с, exit 0.

Полные 4 затронутых пакета (server, config, crypto, offline encryption CLI): [обычные](packages.log) PASS, [race-short](packages-race.log) PASS. [Vet](vet.log) exit 0. [Отпечаток](fingerprint.txt): 480 Go inputs, a05f5a0fddcb5d175ce180738d10b5097f4fd7117e8b39bdc7191d53b516248e. Интеграция раунда 5 на предыдущем отпечатке [прошла](../round-5/integration/status.txt); повтор полного Q1/Q2 на новом отпечатке не заявлен.

```sh
cd server
export GOMAXPROCS=4 GOWORK=off GOCACHE=/private/tmp/vaultdb-check-go-cache GOMEMLIMIT=3GiB GOGC=100
go test -p 2 -race -count=3 -timeout=90s -v -run '^TestEncryptionRuntimeRejectsUnsupportedMode$' ./cmd/vaultdb-server
go test -p 2 -count=1 -timeout=90s ./cmd/vaultdb-server ./internal/config ./internal/core/crypto ./cmd/vaultdb-encrypt
go test -p 2 -race -short -count=1 -timeout=90s ./cmd/vaultdb-server ./internal/config ./internal/core/crypto ./cmd/vaultdb-encrypt
go vet -p 2 ./cmd/vaultdb-server ./internal/config ./internal/core/crypto ./cmd/vaultdb-encrypt
```

Не реализована полная TDE: опасный legacy nonce reuse, формат файлов и WAL, запись/чтение зашифрованных страниц, проверенная миграция, ротация ключей, backup/restore и crash recovery остаются открыты. Никакой формат не менялся, защиты данных на диске не заявлено. CR-06/R1/Q1 остаются частичными.
