# A3 · PGWire Bind, конвейер и явный ROLLBACK

Проверка локальной ветки `check` на рабочем дереве поверх `68a4d8507359e2f7cefc6e332bc7b388dbd5195c`. [SHA-256 восьми файлов блока](pgwire-files.log) привязывает проверку к новым и изменённым файлам. Apple M4, Go 1.26.10, darwin/arm64. Тестовые базы и слушатели `127.0.0.1:0` создаются на время проверки.

## Воспроизведение и исправления

- На исходном дереве pgx `ExecParams` внутри явной транзакции получил `INSERT 0 0` для одной принятой к буферизации строки. Теперь обычный `INSERT … VALUES` сообщает число принятых строк. Транзакция всё ещё буферизует изменения до COMMIT. Изменение счётчика применяется к обычному VALUES. [Исходный результат](before.log), [SQL-исполнитель](../../../../../server/internal/core/executor/commands/dml/insert.go).
- Исходный PGWire принял INSERT с недостающим и лишним значением Bind. В таблице оказалось три строки вместо одной, две новые группы INSERT/COMMIT зафиксированы в WAL. Теперь проверяется число параметров, а после ошибки расширенной команды сообщения отбрасываются до Sync. После ошибочного Bind последующий Execute не может вызвать предыдущий portal. SQL-парсер отвергает `$0`. [До изменения](pgwire-arity-before.log), [Bind](../../../../../server/internal/protocol/pgwire/extended.go), [цикл сообщений](../../../../../server/internal/protocol/pgwire/query.go).
- Общий подсчёт параметров использует SQL lexer. Тест проверяет максимальный индекс в вызове функции с подзапросом и CAST, предикатах IN и BETWEEN, повторяющиеся ссылки и поддерживаемые строковые литералы. В промежуточной обвязке проверялись комментарии и идентификаторы в двойных кавычках. Текущий SQL-парсер эти конструкции отвергает при разборе, поэтому проверка подсчёта использует допустимые SQL-выражения. [Промежуточный журнал](pgwire-focused.log), [счётчик](../../../../../server/internal/core/executor/bind_parameter_count.go).

## Проверяемые исходы

Реальный pgx проверяет переходы ReadyForQuery `I → T → I` для BEGIN и ROLLBACK через ExecParams. Параметризованный INSERT сообщает одну буферизованную строку, строка видна в собственном снимке, после ROLLBACK выборка пуста. Суффикс WAL свободен от INSERT, COMMIT и ABORT для этой транзакции. После двух повторных открытий полный поиск и поиск по первичному ключу по-прежнему пусты.

Пропущенное или лишнее значение Bind и параметр нулевого индекса вызывают ошибку без CommandComplete для INSERT. В конвейере после ошибки Bind драйвер получает ошибку и ReadyForQuery при Sync, второй INSERT пропускается. Итоговое содержимое таблицы и журнал сверены.

Повторены прежние тесты WAL Sync, ошибки Sync, потерянного TCP-ответа, обычного параметризованного SQL и проверки форматов результата. Целевой набор executor содержит два ранее согласованных сценария D4. [Новые интеграционные тесты](../../../../../server/internal/protocol/pgwire/acceptance_a3_test.go).

## Команды

Запуск из `server`. Системное ограничение на bind временных портов в первой попытке устранено разрешением только на запуск этих тестов с loopback-соединениями.

```sh
export GOWORK=off GOMAXPROCS=4 GOCACHE=/private/tmp/vaultdb-check-go-cache
pattern='^(TestAcceptancePGWireExtendedRollbackWAL|TestPGWireExecParamsRejectsInvalidDMLParameters|TestPGWireExtendedTransactionControl|TestPGWireIntegration_ExtendedQuery|TestPGWireCommitSync|TestPGWireCommitDisconnect|TestPGWireCommitDurability|TestBindValidatesResultFormats|TestBindParameterCountUsesSQLTokens|TestUpsertWritesMixedBatch|TestUpsertRejectsAmbiguousConflictAndRollsBackInsert)$'
go test -p 2 ./internal/protocol/pgwire ./internal/core/executor -run "$pattern" -count=1 -timeout=90s -v
go test -p 2 -race ./internal/protocol/pgwire ./internal/core/executor -run "$pattern" -count=3 -timeout=3m -v
git -c core.fsmonitor=false diff --check
```

Обычный целевой прогон прошёл в обоих пакетах (PGWire 4,532 с, executor 0,459 с). Три повтора с детектором гонок также прошли (PGWire 25,464 с, executor 3,256 с). `git diff --check` прошёл. [Обычный прогон](pgwire-focused-final.log), [детектор гонок](pgwire-race.log), [коды выхода](pgwire-status.log).

Незакрытые работы затрагивают общие критерии Q1/Q2 и W4 для аварийного режима `synchronous_commit=off`. Наличие параметра внутри сложного выражения учитывается при проверке количества. Полнота вычисления всех выражений после Bind и PostgreSQL CancelRequest требуют отдельных проверок. Результат этой серии относится к указанным SQL и сценарию разрыва TCP из исходной A3.
