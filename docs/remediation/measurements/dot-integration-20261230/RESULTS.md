# VaultDB · интеграция 30.12.2026 после PF25

Прогон на MacBook M4, рабочая копия check (HEAD, версия Go и параметры в [env.txt](env.txt)). Параллельность пакетов 2, GOMAXPROCS=4, GOMEMLIMIT=3GiB, GOGC=100, GOWORK=off. Тесты последовательны. [Отпечаток перед](before.txt) совпал с [отпечатком после](after.txt); новые тесты 2PC добавлены только после этого, отдельный [отпечаток](after-2pc-tests.txt). История команд и exit code: [status.txt](status.txt), точные команды — `*.cmd`, результаты — `*.log`.

## Единая сборка до добавления тестов 2PC

| Проверка | Результат |
|---|---|
| `go vet -p 2 ./...` | PASS, exit 0 |
| `go test -p 2 -count=1 -timeout=8m ./...` | PASS, 49 пакетов с тестами; 3 без тестов |
| `go test -p 2 -race -short -count=1 -timeout=8m ./...` | PASS, 49 пакетов с тестами; 3 без тестов |
| `go test -p 2 -tags chaos -count=3 -run '^TestChaosCrashRecovery$' -v -timeout=2m ./cmd/vaultdb-server` | PASS ×3; каждый раз 64 из 64 подтверждённых записей, 0 неподтверждённых |
| `python3 ../docs/remediation/baseline/compatibility.py` | PASS — два открытия старой базы после нормального и аварийного завершения |
| `python3 ../docs/remediation/baseline/reproduce.py --compatible --race` | PASS — совместимые исходные сценарии |

Прогон 00:30:03–00:35:07 МСК. Проверены встроенный API, SQL, HTTP, PGWire, WAL, хранилище, пул, поддерживаемые сценарии восстановления. Это не означает, что все сценарии Q1/Q2 приняты: отдельные длительные, безопасность, клиенты других языков, C++, полная производительность, Raft и 2PC требуют собственной приёмки. Crash-тест моделирует сбой процесса, не потерю питания.

## R3 · тесты текущего прототипа 2PC

Источник `server/internal/cluster/tx2pc/coordinator_test.go`: три теста (локальные терминальные состояния/отрицательные сценарии, 64 независимые конкурентные транзакции, 64 гонки противоположных решений COMMIT/ROLLBACK). `go test -race -v -count=3 -timeout=30s ./internal/cluster/tx2pc` PASS (9 верхнеуровневых прогонов), [лог](2pc-unit-race.log); `go vet ./internal/cluster/tx2pc` PASS. Это потокобезопасность map и локального автомата, не распределённая атомарность.

Отдельная открытая приёмка, которую нельзя засчитывать как PASS: `go test -tags distributed_acceptance -run '^TestR3RepeatedCommitIsIdempotent$' -v -count=1 -timeout=30s ./internal/cluster/tx2pc`. [Лог](2pc-r3-acceptance.log), exit 1. Повторный COMMIT после успешного решения возвращает `transaction not prepared`, хотя R3 требует идемпотентной доставки. Фикстура `server/internal/cluster/tx2pc/distributed_acceptance_test.go` сохраняет явную красную проверку для разработки реального протокола. R3 и PF31 остаются блокированными до этапа E; не заменять durable PREPARE/YES, устойчивое решение и независимых участников простой map или локальными тестами. Нужны потеря сети, рестарт координатора/участников, отказ до/после решения, повтор COMMIT/ABORT и отсутствие противоположных исходов.

Не было изменений в производственной реализации 2PC и не изменялись ветки/удалённый репозиторий. Добавленные тесты проверены отдельно; полный Go-прогон выше относится к сборке перед их добавлением.
