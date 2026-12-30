# W4 и A3 · потерянный ответ при фиксации

Проверка локальной ветки `check` на `68a4d8507359e2f7cefc6e332bc7b388dbd5195c` с текущими изменениями. Сохранены предшествующие сценарии [A3](../../README.md#a3--p1--подтверждение-транзакции-через-расширенный-pgwire-и-go) и [HTTP/PF11/PF28](../round-2-http/RESULTS.md). В этом блоке добавлены тесты и общая тестовая обвязка.

## Проверенные исходы

| Путь | Сценарий | Наблюдаемый результат |
| --- | --- | --- |
| PGWire simple и extended | Восемь разрывов loopback TCP с RST после входа в WAL Sync. Явный COMMIT и autocommit, успешный Sync и единичный отказ. | До Sync на сокете нет ни одного байта ответа. После разрыва обработчик сохраняет сессию до решения, затем выходит. Успешный Sync оставляет 0 несинхронизированных записей WAL. При отказе движок сохраняет `ErrCommitUnknown` и причину. В журнале один `OpPageInsert` и один `OpCommit` с тем же XID, оба повторных открытия дают ровно строку `1`. |
| PGWire simple и extended | Два разрыва до исполнения COMMIT. В extended выполнены Parse и Bind COMMIT, Execute не отправлен. | Записи об изменении и решении отсутствуют. После двух повторных открытий строки отсутствуют. |
| Go embedded | Четыре сочетания explicit/autocommit и успешного/неуспешного Sync. После входа в Sync отменён контекст и конкурентно вызван `Close`. В explicit `Tx.Commit` не принимает контекст, поэтому отменён контекст уже завершённого `Tx.QueryContext`. | Ни фиксация, ни `Close` не возвращаются до снятия барьера. После успешного Sync вызов подтверждает успех. Отказ доступен через `errors.Is` и для `ErrCommitUnknown`, и для инъекции. Повторный `Commit` либо `Rollback` того же Tx возвращает `ErrTxDone`. После записей аудита, созданных на подготовке, в журнале одна пара insert/commit. Два открытия дают строку `1`. |
| HTTP JSON и SSE | Восемь отмен loopback-запроса после начала WAL Sync. Явный COMMIT и autocommit, успешный Sync и единичный отказ. | Клиент получает `context.Canceled` без байтов ответа. Активная аренда сохраняется до решения и освобождается после него. При отказе следующая попытка записи получает ошибку неизвестного исхода. Журнал содержит одну пару insert/commit с общим XID. Через HTTP-обработчик после каждого из двух открытий читается ровно строка `1`. |
| Открытые соединения и движок | Прежние `TestPGWireCommitSync`, `TestHTTPCommitSync`, `TestEmbeddedCommitSync`, `TestPGWireExtendedTransactionControl`, `TestEmbeddedTransactionLifecycle` и `TestAtomicAsyncClose`. | Проверены ACK после Sync, наблюдаемый отказ, состояние ReadyForQuery, откат, освобождение сессии, запрет записи после отказа в Go и PGWire, асинхронный COMMIT и сброс очереди при штатном закрытии движка. PGWire возвращает `ErrorResponse` без `CommandComplete` для отказавшего COMMIT. |

Тесты блокируют `Sync` реального WAL-файла после записи решения, используют каналы и таймауты. В сценарии с разрывом PGWire сервер сам завершает обработчик после освобождения барьера. Тесты сверяют полную выборку и выборку по первичному ключу. Инъекция возвращает ошибку один раз, поэтому последующий штатный `Close` синхронизирует ранее записанное решение. Наличие строки после такого отказа устанавливает один возможный исход. Потеря питания, длительная недоступность диска и падение процесса в этой серии не моделировались.

Тесты: [Go](../../../../server/commit_sync_test.go), [PGWire](../../../../server/internal/protocol/pgwire/commit_sync_test.go), [HTTP](../../../../server/internal/httpserver/commit_disconnect_test.go), [WAL-файл и повторное открытие](../../../../server/internal/testutil/commit_wal.go).

## Среда, команды и результаты

macOS 27.2.1 (26B131), darwin/arm64, Go 1.26.10, локальный M4. Рабочий каталог `server`. Включено разрешение sandbox на временные loopback-порты для тестов HTTP и PGWire. При исходной попытке без этого разрешения `bind` был запрещён. Первая версия проверки WAL в Go включала в счётчик две фиксации аудита при подготовке схемы. В окончательной обвязке сравнивается суффикс WAL после подготовки, с прежней проверкой точной пары операций.

```sh
export GOMAXPROCS=4 GOWORK=off GOCACHE=/private/tmp/vaultdb-check-go-cache
pattern='Test(EmbeddedCommitSync|EmbeddedCommitInterrupted|EmbeddedTransactionLifecycle|PGWireCommitSync|PGWireCommitDisconnect|PGWireExtendedTransactionControl|HTTPLeaseDisconnectDuringCommit|HTTPCommitSync|AtomicAsyncClose)$'
go test -p 2 . ./internal/protocol/pgwire ./internal/httpserver ./internal/core/executor/commands/tx -run "$pattern" -count=1 -timeout=90s
go test -p 2 -race . ./internal/protocol/pgwire ./internal/httpserver ./internal/core/executor/commands/tx -run "$pattern" -count=3 -timeout=3m
go vet . ./internal/protocol/pgwire ./internal/httpserver ./internal/testutil
gofmt -l commit_sync_test.go internal/protocol/pgwire/commit_sync_test.go internal/httpserver/commit_disconnect_test.go internal/testutil/commit_wal.go
git -c core.fsmonitor=false diff --check
```

| Прогон | Go | PGWire | HTTP | Движок Tx | Код выхода |
| --- | --- | --- | --- | --- | --- |
| Обычный, один проход | PASS, 4.887 с | PASS, 5.427 с | PASS, 3.191 с | PASS, 0.414 с | 0 |
| Race, три прохода | PASS, 12.920 с | PASS, 15.079 с | PASS, 8.629 с | PASS, 1.889 с | 0 |
| Race, один проход на фиксированной копии | PASS, 5.336 с | PASS, 6.017 с | PASS, 4.273 с | PASS, 1.581 с | 0 |

Фиксированная копия `/private/tmp/vaultdb-lost-ack.nl7qv37b` содержит 476 отслеживаемых или неигнорируемых файлов из `server`. SHA-256 копии `1ceffcf45d3376ed49957b174e42fcb1cba103f6c42e439083b1b8d7fc316017`. Отпечаток вычислен на отсортированных относительных путях с байтом NUL и сырым SHA-256 содержимого каждого файла. На копии выполнена та же команда race с `-count=1 -timeout=90s`.

`go vet`, проверка форматирования и пробелов во всех четырёх тестовых файлах, `git diff --check` прошли. Отпечатки SHA-256 изменённых исходников:

```text
b4c152ec7aae3fe63e0b93fbd0db86b91bb762def288267c36ba8f5bdf6f1bd6  commit_sync_test.go
1e63b5c356f0a3b9542f9474a297673746e76d7ec2e0274f651c6914d9ad359e  internal/protocol/pgwire/commit_sync_test.go
9e1df1180a2ac576801957826ac997bd4c59f9e9b77b4007890b0a09c97b130c  internal/httpserver/commit_disconnect_test.go
6769732129ef818cd280b5bb70761a98bf8c968b51a7ade98f9d6a247b4f44b2  internal/testutil/commit_wal.go
```

## Оставшаяся приёмка и следующий шаг

Провести интеграционные Q1 и Q2 на общей конечной сборке. Учитывать отдельные сценарии аварийного рестарта и долговечности из W3/W6. `synchronous_commit=off` проверен на уровне движка для autocommit и explicit с нормальным закрытием. Для API в этой серии проверен режим по умолчанию. Окно потери `off` при аварийном завершении следует сверить с журналом и текущим описанием в [документации WAL](../../../wal.md). При потере сетевого ответа или `ErrCommitUnknown` результат сверяется после повторного открытия по ключу операции до возможного повтора.
