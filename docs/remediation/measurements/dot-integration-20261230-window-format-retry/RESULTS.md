# Общая интеграция PF24/PF25 и предыдущих изменений · 30.12.2026

Первый прогон в 18:37–18:43 МСК на 490 804b3f07: [status](../dot-integration-20261230-window-format/status.txt), 52 обычных PASS, race 51 PASS и HTTP FAIL (connection refused в тесте с фиксированным ожиданием 300ms). Остальные 7 шагов PASS. Сбой не скрыт; [диагноз и исправление теста готовности](../dot-tls-readiness/RESULTS.md), проверка двух тестов ×10 под race PASS, production TLS не изменён.

Второй полный прогон 18:45–18:50 МСК на [отпечатке](before.txt) 490 1ec436d1e0aa2e4fd7d61cb419685faeb30c399aa538eee11995dc758ff70632. [Среда](env.txt) и [коды выхода](status.txt). Все 8 шагов exit 0, [манифест до](all-go-before.txt) и [после](all-go-after.txt) идентичен. Отпечаток стабилен до/после и на каждом шаге.

| Проверка | Итог |
|---|---|
| [go vet](vet.log) | PASS |
| [go test](ordinary.log) | 52 пакета PASS, один без тестов |
| [go test -race -short](race.log) | 52 пакета PASS, один без тестов |
| [Chaos crash recovery](chaos.log) | ×3 PASS; 64/64 подтверждённых и 0 неподтверждённых в каждом повторе |
| [Совместимость старого формата](compatibility.log) | clean/without-close, два повторных открытия каждого PASS |
| [Исходные совместимые регрессии с race](reproduce.log) | PASS |
| [git diff --check](diff.log) | PASS |
| [gofmt -l](format.log) | PASS |

Из server: GOCACHE=/private/tmp/vaultdb-check-go-cache bash ../docs/remediation/measurements/round-4/integrate.sh ../docs/remediation/measurements/dot-integration-repeat

Это единая локальная проверка текущего Go-дерева, а не строгая полная приёмка всех 61 карточки. PF24/PF25 остаются частичными по указанным в их отчётах критериям, Q1/Q2/кластер/внешние CI/security gates открыты. Повторять при изменении Go-отпечатка.
