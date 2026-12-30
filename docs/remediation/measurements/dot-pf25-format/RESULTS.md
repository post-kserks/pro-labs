# PF25 — форматирование AST и координаты лексера

30.12.2026, 18:33–18:36 МСК. MacBook Apple M4 / darwin-arm64. Локальная работа поверх текущего check, формат хранения/AST/лексер не менялись.

## Диагноз

Lexer.New уже строит индекс переносов строк за один проход по []rune, newToken использует sort.SearchInts; координаты не требуют повторного сканирования исходного текста. Оставшийся измеримый источник O(n²) — FormatExpression, который создавал строку каждого поддерева перед fmt.Sprintf родителя (AND/OR, бинарные выражения, CASE и т.д.). SELECT тоже сначала материализовал строки полей, условий и вложенных SELECT.

## Исправление

В parser.go добавлены локальные writeExpression/writeSelectStatement с одним strings.Builder, рекурсивно записывающие символы, литералы и части выражений без промежуточного полного текста. Integer/float добавляются через strconv.AppendInt/AppendFloat с локальным буфером. Не меняли структуру AST, синтаксис, семантику SQL, пути выполнения, escape-поведение и координаты. Функции FormatExpression/FormatSelectStatement/FormatStatement сохраняют сигнатуры. [Разница реализации](implementation.diff).

## Измерения

Два тестовых бинарника собраны из одного состояния parser, lexer с одинаковым набором тестов; до — через Go overlay оригинального parser.go, после — текущий parser.go. GOMAXPROCS=4, GOWORK=off, GOMEMLIMIT=3GiB, GOGC=100. Пять чередующихся пар, 150ms/benchmark, 1s пауза между вызовами. Chain: предварительно разобранный SELECT с левосторонней последовательностью 1/16/128/1024 AND-предикатов, FormatStatement. ParseUncached: прямой Parse без кеша, короткий SELECT и многострочные INSERT с 16/256/1024 строками, разными id и Unicode-значениями; повтор одного SQL не использует AST cache. Это контроль независимого short/long parse path, не доказательство пропускной способности уникальных запросов через общий session AST cache.

[Среда](repro-environment.txt), сырые [до](paired-before.log) и [после](paired-after.log). Медианы пяти замеров:

| Сценарий | ns/op до | ns/op после | B/op до | B/op после | alloc/op до | alloc/op после |
|---|---:|---:|---:|---:|---:|---:|
| Format/Chain1 | 133.6 | 74.92 | 176 | 120 | 8 | 4 |
| Format/Chain16 | 2517 | 447.2 | 3456 | 504 | 113 | 6 |
| Format/Chain128 | 29752 | 3571 | 134273 | 5368 | 925 | 10 |
| Format/Chain1024 | 1077017 | 34662 | 8352213 | 62968 | 8102 | 17 |
| Parse/Short | 907.8 | 887.9 | 3904 | 3904 | 23 | 23 |
| Parse/Insert16 | 5807 | 5789 | 14544 | 14544 | 116 | 116 |
| Parse/Insert256 | 95671 | 96976 | 253104 | 253104 | 1568 | 1568 |
| Parse/Insert1024 | 473766 | 474301 | 1449266 | 1449268 | 6210 | 6210 |

На 1024 условиях — в 31.1 раза быстрее, −99.25% B/op, 8102→17 allocs/op. Временная зависимость для 16→128→1024 условий теперь близка к линейной, память растёт ступенчато из-за геометрического роста буфера, а не от пересоздания каждого префикса. Диапазон 1024 до: 1,048,593–1,089,693ns/op, после: 33,692–35,441ns/op. На коротком SELECT форматирование ускорилось на 43.9%. Различия медиан прямого парсинга −2.2%…+1.4%, allocs неизменны, один выброс Insert1024 после 605422ns/op сохранён в логах. p95/p99 не вычислялись.

Команды:
```sh
export GOMAXPROCS=4 GOWORK=off GOMEMLIMIT=3GiB GOGC=100
go test -c -p 2 -overlay=/private/tmp/pf25-format/before.json -o /private/tmp/pf25-format/before.test ./internal/core/parser
go test -c -p 2 -o /private/tmp/pf25-format/after.test ./internal/core/parser
for i in 1 2 3 4 5; do
 for v in before after; do
  /private/tmp/pf25-format/$v.test -test.run '^$' -test.bench '^BenchmarkPF25' -test.benchmem -test.benchtime 150ms
  sleep 1
 done
done
```
Для восстановления baseline в отдельной копии отменить implementation.diff, сохранив одинаковый тест pf25_format_test.go. После: go test -run '^$' -bench '^BenchmarkPF25' -benchmem -benchtime=150ms ./internal/core/parser.

## Корректность и границы

[Тесты исходного бинарника](before-test.log), [после](after-test.log) PASS. Добавлены проверки точной строки на 1/16/128/1024 условий, 8 горутин ×4 форматирования общего AST без изменений, Unicode/многострочные координаты и парсинг 1024 разных строк INSERT. Проверены старые тесты FormatExpression. Корпус 6 SELECT (JOIN, aliases, DISTINCT, CASE, вложенный SELECT, GROUP/HAVING, ORDER/LIMIT/OFFSET, window) и 4 выражения (literal quote/backslash/Unicode, min-int, float, window), [до](before-format.txt) и [после](after-format.txt) byte-for-byte identical через cmp. Не объявляем полную обратимость: старый formatter не сериализовал все SQL конструкции, экранирование строковых литералов с кавычкой и параметрический LIMIT/OFFSET уже были неполными, вывод сохранён без изменения этого поведения (см. corpus). Исполнение конкурентных AST пользователями иных путей и Q2 требуют общей интеграционной проверки.

```sh
go test -p 2 -race -count=3 -timeout=90s ./internal/core/parser ./internal/core/lexer
```
[race.log](race.log): оба пакета PASS (parser 1.403s, lexer 1.254s). Ускорение и рост памяти форматирования подтверждены; полная PF25 не объявляется принятой до проверки оставшихся критериев (уникальные long INSERT на session path, общая интеграционная/Q2 приёмка, известные границы сериализации).
