# PF29 — встроенный Go API, ленивые кеши однооператорных сессий

30.12.2026, 18:17–18:19 МСК, MacBook Apple M4 / darwin-arm64. Смена формата хранения, переиспользование сессий, изменение контракта Tx не выполнялись.

## Диагноз и исправление

Каждый QueryContext создавал новый Session, сразу выделяя карты plan cache (ёмкость 1000), result cache (256), даже когда эти структуры не используются на однооператорном пути. Добавлен явный SessionConfig.LazyCaches только для новых однооператорных QueryContext через newQuerySession. При вызове геттеров кеши по-прежнему создаются с прежними параметрами, указатель и настройки защищены session mutex, invalidation отсутствующего кеша не выделяет память. Tx создаёт обычную сессию; HTTP и PGWire конфигурации не менялись. Не используется пул. Текущий код не включает кеш результата. [Точная разница реализации](implementation.diff).

## Измерения

Оба бинарника собраны отдельно, до/после через Go overlay исходных vaultdb.go, session.go, pf29_test.go, с одним и тем же зафиксированным снимком Go production файлов executor/types (включая параллельный PF26). Бенчмарк до создания сессии использует старый newSession, после — новый newQuerySession, соответствующий публичному пути. Настройки: GOMAXPROCS=4, GOWORK=off, GOMEMLIMIT=3GiB, GOGC=100. Пять чередующихся пар, 300ms/bench, пауза 1с между запусками; каждый отдельный запуск с новой временной БД. Запрос SELECT qty FROM items WHERE id=1, возвращает одну проверенную строку, кеш AST прогрет. Среда и SHA256 бинарников в [repro-environment.txt](repro-environment.txt), сырые замеры в [paired-before.log](paired-before.log), [paired-after.log](paired-after.log). Медианы пяти замеров (min–max):

| Benchmark | До ns/op | После ns/op | До B/op | После B/op | До alloc/op | После alloc/op |
|---|---:|---:|---:|---:|---:|---:|
| QueryContext | 7289 (7166–7662) | 3181 (3139–3295) | 54537 | 3658 | 63 | 50 |
| SessionCreateClose | 3030 (3017–3674) | 280.9 (277.3–291.1) | 51784 | 928 | 20 | 7 |

Медианное время повторного запроса сократилось в 2,29 раза (−56,4%); B/op −93,3%, allocs/op −20,6%. Это не производительность всех SQL-запросов. Создание/Close однооператорной сессии ускорилось в 10,79 раза; B/op −98,2%, allocs/op −65%. Объёмы выделяемой памяти и число аллокаций одинаковы во всех пяти повторах. p95/p99 не вычислялись.

Команды:
```sh
export GOMAXPROCS=4 GOWORK=off GOMEMLIMIT=3GiB GOGC=100
go test -c -p 2 -overlay=/private/tmp/pf29-overlay/before.json -o /private/tmp/pf29-before.test .
go test -c -p 2 -overlay=/private/tmp/pf29-overlay/after.json -o /private/tmp/pf29-after.test .
for i in 1 2 3 4 5; do
 for v in before after; do
  /private/tmp/pf29-$v.test -test.run '^$' -test.bench '^BenchmarkPF29$' -test.benchmem -test.benchtime 300ms
  sleep 1
 done
done
```
Для воспроизведения нормального бенчмарка после изменений: go test -run '^$' -bench '^BenchmarkPF29$' -benchmem -benchtime=300ms . Для исходного сравнения в изолированной копии отменить implementation.diff, заменить вызов newQuerySession на newSession в BenchmarkPF29; остальные исходники не менять.

## Корректность

[before-test.log](before-test.log) и [after-test.log](after-test.log): сценарий изоляции однооператорных вызовов от активного Tx, 8 горутин ×20 чтений, отменённый контекст, независимость SET synchronous_commit, сохранение ID Tx, COMMIT и ErrClosed. После изменения добавлены проверка ожидания Close при реально заблокированном и затем отменённом запросе и проверка ленивых кешей (отсутствие аллокаций при invalidation, устойчивость указателей, независимость сессий).

```sh
go test -p 2 -race -count=3 -timeout=90s -run 'Test(PF29|EmbeddedTransactionLifecycle|AcceptanceEmbeddedInterruptedStatementPreservesTx|EmbeddedCommit)' . ./internal/core/executor
```
[race.log](race.log): оба пакета PASS (vaultdb 12.376s, executor 1.345s), включены действующие A1 и durability/cancel regression. Реальная one-shot QueryContext блокируется на statement gate до отмены, Close ждёт освобождения вызова; Tx не делит сессию. Обещание меньших B/op и allocs/op подтверждено; Q2 и общая интеграционная приёмка актуального отпечатка остаются за интегратором, полная карточка формально не зачтена самостоятельно.
