# HTTP TLS test readiness · 30.12.2026

[Первый общий прогон](../dot-integration-20261230-window-format/status.txt) на 490 804b3f07: обычные 52 пакета PASS, race 51 PASS/HTTP FAIL, все остальные шаги PASS. [Полный отрицательный лог](../dot-integration-20261230-window-format/race.log) содержит TestRequireTLSForTokenRejection: connection refused после фиксированного ожидания 300 ms. Признаков DATA RACE нет; отказ запуска тогда не диагностировался тестом, поэтому причина не считается доказанным дефектом production TLS.

[Исправление тестовой фикстуры](../../../../server/internal/httpserver/middleware_test.go): до запросов ожидается реальный успешный /health с ограничением времени, проверяется преждевременный выход Start, ошибка запуска/завершения и ожидание shutdown. TLS-disabled warning тест больше не ждёт фиксированное время. TestRequireTLSForTokenRejection намеренно откладывает запуск на 400 ms (> бывших 300 ms), затем неизменно проверяет реальный HTTP 400 для bearer и HTTP 200 /health без токена. Production-код, разрешения и утверждения теста не изменены.

[Целевой повтор](race.log): оба теста ×10 с race, 20 PASS, 7.067s, exit 0. На новом манифесте тестов запускается полный повтор интеграции. Не утверждаем устранение всех возможных гонок старта/закрытия и коллизий портов.

```sh
cd server
export GOMAXPROCS=4 GOWORK=off GOCACHE=/private/tmp/vaultdb-check-go-cache GOMEMLIMIT=3GiB GOGC=100
go test -p 2 -race -count=10 -timeout=90s -v -run '^Test(TLSDisabledWarningLogged|RequireTLSForTokenRejection)$' ./internal/httpserver
```
