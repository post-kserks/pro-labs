# CR-14 / R1 · SQL RBAC, контроль транзакций и отозванные токены

30.12.2026, 18:04–18:09 МСК. Рабочее дерево check поверх 68a4d85, после раунда 5 и локального CR-06. Ветки не переключались, исходники не публиковались. Тестовые данные изолированы.

## До

[Повторный отрицательный прогон](before-all.log) показывает, что writer получает permission denied для CREATE_TABLE, а reader — для BEGIN, как через HTTP, так и через PGWire. Прямая проверка auth выявила несогласованные имена пяти DDL-операций и отсутствие разрешений контроля транзакций. Provider с ошибочно заданным grant для пустой роли мог авторизовать неизвестный токен; повторно зарегистрированный после отзыва токен оставался невалидным для ValidateToken, но возвращал роль и проходил CheckPermission. [Первый прогон](before.log) сохранён исторически; фикстура HTTP уточнена для корректного завершения независимых subtest.

## После

[manager.go](../../../../server/internal/auth/manager.go): точное сопоставление проверенных CREATE/DROP/ALTER TABLE и CREATE/DROP INDEX с AST names, а также ROLLBACK TO/RELEASE SAVEPOINT. Контроль транзакций BEGIN/COMMIT/ROLLBACK/SAVEPOINT/ROLLBACK TO/RELEASE разрешён writer и reader без предоставления reader DML. Неизвестная/отозванная идентичность отклоняется до динамических grants; отзыв учитывается GetTokenRole даже после AddToken. Объект-специфичный grant не заменяет глобальный. Не используется общее преобразование подчёркиваний для COPY/CREATE VIEW/CREATE TRIGGER и иных непроверенных операций.

- [auth fixture](../../../../server/internal/auth/sql_role_regression_test.go): соответствие разрешений, заведомо запрещённые операции, глобальные/объектные grants и отозванные токены.
- [HTTP fixture](../../../../server/internal/httpserver/sql_role_regression_test.go): реальный handler с выключенным loopback bypass, writer DDL, SAVEPOINT/ROLLBACK TO/RELEASE/COMMIT и точная проверка восстановленных строк; reader SELECT в транзакции, запрет DDL/DML, запрет административных операций writer.
- [PGWire fixture](../../../../server/internal/protocol/pgwire/sql_role_regression_test.go): реальное loopback-соединение с bearer token в password, DDL, COMMIT/ROLLBACK, проверка COUNT, отказ SQL на уже открытом соединении после RevokeToken + AddToken. [Промежуточный лог](after-first.log) сохранил известное ограничение pgx high-level simple-mode (standard_conforming_strings); для считывания COUNT использован поддерживаемый extended protocol, SQL-команды без параметров выполнялись simple query.
- [Целевой race-прогон](race.log): 15 верхнеуровневых тестов в трёх пакетах ×3, включая старые проверки CheckPermission и административных маршрутов, 45 PASS.

```sh
cd server
export GOMAXPROCS=4 GOWORK=off GOCACHE=/private/tmp/vaultdb-check-go-cache GOMEMLIMIT=3GiB GOGC=100
go test -p 2 -race -count=3 -timeout=90s -v -run '^Test(SQLRole|AdminRoutesRequireAuthenticatedAdmin|AdminRevokeDisabledAuth|HTTPEnforcesRBAC|PGWireAuth_RBACAppliesToToken|CheckPermission)' ./internal/auth ./internal/httpserver ./internal/protocol/pgwire
go test -p 2 -count=1 -timeout=3m ./internal/auth ./internal/httpserver ./internal/protocol/pgwire ./internal/core/executor/commands/auth
go test -p 2 -race -short -count=1 -timeout=3m ./internal/auth ./internal/httpserver ./internal/protocol/pgwire ./internal/core/executor/commands/auth
go vet -p 2 ./internal/auth ./internal/httpserver ./internal/protocol/pgwire ./internal/core/executor/commands/auth ./internal/core/executor
```

Контроль открытых критериев: авторизация COPY с направлением и файлами, view/trigger/подзапросы, объектные grants и подключение динамических ролей, полнота RLS по клиентским путям, смена роли во время незавершённой транзакции, отзыв во время уже выполняющегося запроса, полный security gate. Действующие глобальные права writer на таблицы и индексы не являются объектной изоляцией. Полная карточка CR-14/R1/Q1 не принята.

## Полные затронутые пакеты

[Обычные тесты](packages.log): 4/4 PASS. [Race-short](packages-race.log): 4/4 PASS. [Vet](vet.log): exit 0. [Отпечаток](fingerprint.txt): 483 402e9642a2fb39139af3975945c40780bf9595dc96dde8e051be0e85f487907c. Единая интеграция round 5 была на прежнем отпечатке, требуется новый полный прогон после изменений.
