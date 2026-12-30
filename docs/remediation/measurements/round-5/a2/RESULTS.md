# A2 · Ошибка записи ответа JSON BEGIN

В рабочем дереве check поверх `68a4d8507359e2f7cefc6e332bc7b388dbd5195c` проверен `POST /api/query` с пулом из одной сессии. `ResponseWriter` возвращает `io.ErrClosedPipe` при попытке отправить JSON с `session_id`. До исправления [тест](before.log) обнаружил `Active=1, Idle=0, Max=1` после выхода из обработчика. После исправления возвращается одна аренда, исходный идентификатор исчезает, активная транзакция освобождается, а новые BEGIN и ROLLBACK проходят на том же пуле. [Тест](../../../../../server/internal/httpserver/transaction_lifecycle_test.go), [обработчик](../../../../../server/internal/httpserver/server_handlers.go), [запись JSON](../../../../../server/internal/httpserver/server_middleware.go).

Прогон из `server` на Apple M4, macOS 27.2.1 (26B131), darwin/arm64, Go 1.26.10.

```sh
export GOMAXPROCS=4 GOWORK=off GOCACHE=/private/tmp/vaultdb-check-go-cache GOMEMLIMIT=3GiB GOGC=100
go test -p 2 -count=1 -timeout=90s -v -run '^TestHTTPJSONBeginWriteFailure$' ./internal/httpserver
pattern='^Test(HTTPJSONBeginWriteFailure|HTTPStreamBeginFlushFailure|HTTPTransactionReleasesPoolLease|AcceptanceHTTP.*|HTTPInvalidSQLReleasesOwnedLease|HTTPDrainJoinsHandlerAfterTimeout|TransactionLeaseBoundToBearer|HTTPLeaseDisconnectDuringCommit|HTTPCommitSync|SessionStoreStopDuringLease)$'
go test -p 2 -race -count=3 -timeout=4m -v -run "$pattern" ./internal/httpserver
git -c core.fsmonitor=false diff --check -- internal/httpserver/server_handlers.go internal/httpserver/server_middleware.go internal/httpserver/transaction_lifecycle_test.go
```

12 тестов прошли по три раза с детектором гонок, пакет занял 26,573 с. Первый запуск в sandbox прерван при открытии временного loopback-порта. Повтор с доступом к loopback завершился с кодом 0. `gofmt` применён к трём файлам, проверка SHA-256 и `git diff --check` прошли. Сохранены [до](before-files.txt), [после](after-files.txt), [сверка](verify-files.log), [прогон с race](race.log), [первый запуск с запретом bind](race-sandbox.log) и [коды выхода](status.txt).

Сценарий охватывает ошибку записи, доступную обработчику. Если сеть теряет ответ после успешного `Write`, клиент может не получить `session_id`, и аренда завершится по TTL. Общий отпечаток и интеграционный прогон фиксируются отдельно, поскольку параллельно менялись другие пакеты.
