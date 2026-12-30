# Общая интеграция VaultDB · 30.12.2026 18:20–18:26 МСК

Проверена рабочая копия check после раунда 5, CR-06, CR-14, PF26 и PF29. [Отпечаток](before.txt): 487 d628a368a2e0d1911da5e646d0e6b25d78d16eeafdd958e70a2da1415578ee31. До/после и после каждого шага идентичны; манифест всех Go-файлов совпал. Все сценарии использовали временные базы, не пользовательское data/. [Среда](env.txt), [коды выхода](status.txt).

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

Воспроизводится из server:
```sh
export GOCACHE=/private/tmp/vaultdb-check-go-cache
bash ../docs/remediation/measurements/round-4/integrate.sh ../docs/remediation/measurements/dot-integration-repeat
```

Общий результат 8/8 exit 0. Не означает полную приёмку Q1/Q2, R2/R3, внешнего CI, security gate либо полноту S4/A1; реестр PF26/PF29 оставлен в частичном статусе. Повторить при изменении Go-отпечатка.
