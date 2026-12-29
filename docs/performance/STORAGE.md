# Производительность хранилища VaultDB

Приоритет P1 у ST-01…07, ST-09…11 и ST-13, P2 у ST-08, ST-12 и ST-14. Сравнение с контрольными сериями и ограничения измерений приведены в [основном отчёте](AUDIT.md).

Аудит текущего рабочего дерева `server/`. Сложность и количество операций выведены из кода. В последнем разделе отдельно приведены наблюдения основного прогона на 10 тыс., 100 тыс. и 1 млн строк. Тесты в критериях приёмки относятся к проверке будущих изменений. Исходные гарантии и границы текущей стабилизации заданы карточками W1–W8, T1–T3 и D1–D4. [План стабилизации](../remediation/README.md), [статус и тесты](../remediation/STATUS.md).

В обозначениях ниже `P` — страницы таблицы, `V` — физические версии строк, `N` — текущие живые строки, `K` — изменяемые строки или размер пакета, `W` — средняя стоимость декодирования или размер строки по контексту, `I` — число индексов, `U` — число уникальных ключей, `C` — число кадров буфера, `B` — байты WAL, `R` — число записей WAL. Оценки для хеш-таблиц используют ожидаемое время доступа. Номера строк относятся к рабочей копии. Команды `rg` рассчитаны на корень репозитория.

## Подготовка данных и наблюдаемость

1. Для каждого из 10 тыс., 100 тыс. и 1 млн строк создать отдельную базу или каталог прогона и детерминированные CSV. Положить файлы под `<dataDir>/pagedb`, каталогом `PageStorageEngine.DataDir()` и выполнить `COPY t FROM 't_000.csv' WITH (FORMAT CSV, HEADER true)` в отдельных autocommit. `COPY FROM STDIN` и абсолютные пути отвергаются. Начать с 10–25 тыс. узких строк на файл. Для 10 тыс. достаточно одного файла, для 100 тыс. — 4–10, для 1 млн — 40–100. При широких строках выдерживать также бюджет по байтам. Лимит в 1 млн строк проверяется после чтения файла целиком.
2. Сохранить `synchronous_commit = 'on'` и действующий WAL. Пакеты сокращают число решений о фиксации, сетевых обменов и разборов SQL. Внутренний `SyncBatchSize=64` всё равно вызывает промежуточный Sync. Если нужны только планы с вторичными индексами, создать их после загрузки. Если замер требует именно PK, FK или работы ограничений при записи, загрузить с целевым DDL и отдельно записать время загрузки. При создании индексов и `ANALYZE` после загрузки сохранить их время отдельно. Проверить количество строк и выборку ключей до снятия baseline.
3. Разделить холодный старт процесса, первый запрос, устойчивую серию по прогретому процессу и прогоны с 1/4/16 клиентами. Повторный запуск очищает внутренний cache и позиционный справочник, а состояние файлового кеша ОС требует отдельной фиксации. Для индекса сравнить точное попадание, промах, узкий и широкий диапазон. Для DML сравнить запрос на один известный ключ и пакет. В сетевом сервере зафиксировать попадания в 30-секундный checkpoint и минутный автовакуум. В обычном embedded `Open` эти фоновые циклы не запускаются. [COPY](../../server/internal/core/executor/commands/dml/copy.go#L55), [настройка сетевого сервера](../../server/cmd/vaultdb-server/main.go#L45), [embedded Open](../../server/vaultdb.go#L38).
4. Снимать до и после серии `/metrics` с разницей счётчиков `vaultdb_queries_total`, histogram count/sum и `vaultdb_wal_entries_total`. В сетевом binary последний подключён через `w.OnAppend`. Он учитывает операции, проходящие через `OnAppend`. Checkpoint marker пишет через `writeLocked` напрямую. Счётчик не отражает количество Sync или записанные байты. `vaultdb_storage_rows` обновляется раз в 30 с. В обычном `Open` нет подключения `OnAppend`. Для `IncCheckpoints`, `IncIndexHit` и `IncIndexMiss` производственных вызовов не найдено. `BufferPool.Stats()` возвращает `Capacity`, `Used`, `DirtyCount` и сканирует кадры под `RLock`. Сетевой endpoint её не экспортирует.
5. Снимать размер единственного `dataDir/wal/vaultdb.wal` и heap-сегментов во времени через `stat` и `du`, интервалы checkpoint, длительность запуска и ошибки из журнала. После truncate WAL разность размеров за всю серию теряет накопленные байты. Отдельно записать клиентское время и ошибки, RSS и CPU процесса, файловые чтения/записи и задержки Sync по доступным инструментам ОС. Для будущей инструментированной сборки добавить счётчики просмотров `P/V/N`, построений `posDirectory`, `Index.Rebuild`, heap allocate/remap, buffer hit/miss/evict и причин Sync, байтов WAL и интервалов блокировок. На уровне Go `wal.OpenFile` принимает файл-обёртку с `Write/Sync`, а `UnsyncedRecords()` показывает текущую глубину недолговечного префикса.

```sh
rg -n 'MaxCopyRows|STDIN|validateCopyPath|readCopyData' server/internal/core/executor/commands/dml/copy.go
rg -n 'checkpointInterval|metricsUpdateInterval|NewAutoVacuum|OnAppend' server/cmd/vaultdb-server/main.go
rg -n 'Inc(Checkpoints|IndexHit|IndexMiss|WALEntries)\(|UnsyncedRecords\(|func .*BufferPool.*Stats' server -g '*.go' -g '!**/*_test.go'
```

## ST-01 · Общая очередь SQL и последовательное подтверждение записи

**Цепочка и доказательство.** `Executor.Run` перед выполнением команды входит в `Manager.EnterStatement`, кроме `KILL`. Канал `publication` создаётся с ёмкостью 1. `executeStatement` для autocommit DML вызывает `storage.AtomicWrite`, который берёт `checkpointMu.RLock` и глобальный `writeMu` вокруг `apply` и синхронного `AppendCommitSync`. Фиксация явной DML-транзакции тоже входит в `AtomicWrite`. SQL-операторы разных таблиц и даже два `SELECT` на одном manager делят один слот. Лидер `WAL.syncUpTo` может покрыть одним Sync несколько уже записанных решений, но обычные SQL-писатели не могут одновременно достичь этой стадии. [Executor](../../server/internal/core/executor/executor.go#L184), [барьер](../../server/internal/core/txmanager/snapshot.go#L18), [AtomicWrite](../../server/internal/core/storage/atomic_write.go#L61), [COMMIT](../../server/internal/core/executor/commands/tx/tx.go), [WAL.syncUpTo](../../server/internal/core/wal/wal.go#L786).

**Стоимость и условия.** Один выполняемый SQL-оператор на manager. Время следующего включает остаток работы держателя и очередь ожидающих клиентов. Длительный скан, COPY и синхронный COMMIT могут задерживать чтение независимой таблицы. Очередь удерживает состояния запросов и соединений, пропорциональные числу ожидающих. Метрика `RecordQuery` стоит после исполнения и включает успешное ожидание барьера. Ранний возврат из `EnterStatement` минует эту метрику.

**Исправление и риск.** Сначала измерить ожидание и удержание обоих барьеров. Затем ввести опубликованную границу видимости и параллельные чтения с закреплением снимка и схемы. Сохранить отдельную сериализацию публикации до появления проверенного механизма группового commit. Снятие барьера без согласования индекса, heap, DDL, RLS/триггеров и дочерних запросов ведёт к смешанным снимкам или чтению незавершённых данных.

**Приёмка.** Два медленных чтения разных таблиц перекрываются во времени. При 1/4/16 клиентах отдельно видны wait/hold на барьерах и syncs/commit. Сохранены фиксация при `on`, неопределённое решение при отказе Sync, отсутствие грязного чтения и тесты `TestBeginSnapshotAcrossReadPaths`, `TestAtomicCommitSync`, `TestCheckpointWriterCrash`.

```sh
rg -n 'EnterStatement\(|publication:|AtomicWrite\(|AppendCommitSync|syncUpTo|RecordQuery' server/internal/core/{executor,storage,txmanager,wal} -g '!**/*_test.go'
```

## ST-02 · PK и UNIQUE сканируют всю таблицу перед изменением

**Цепочка и доказательство.** `InsertCommand.executeImmediateInner`, `validateImportedRows` и callback UPDATE вызывают `enforceUniqueConstraintsReplacing`. Функция собирает PK, `UNIQUE` из схемы и уникальные индексы. При наличии хотя бы одного ключа вызывает `ReadCurrentRows`, затем создаёт отдельную карту ключей в `ValidateUniqueRows` для каждого ограничения. `insertRowsInternal` вдобавок проверяет PK. Для простого PK возможен `Lookup`; без подходящего индекса или с составным PK выполняется дополнительный `scanTuples`. [SQL-валидация](../../server/internal/core/executor/commands/dml/shared.go#L254), [карта ключей](../../server/internal/core/storage/page_engine_index.go#L230), [проверка в хранилище](../../server/internal/core/storage/page_engine_io.go#L445), [UPDATE](../../server/internal/core/executor/commands/dml/update.go#L205).

**Стоимость и условия.** Нижняя оценка для одного INSERT/COPY и успешного UPDATE с уникальным ключом — `O(P + V + N·W + U·(N+K))` без учёта длины ключей и записи. В памяти живые строки, входной пакет и как минимум одна карта `O(N+K)` при валидации. Для вставки одной строки за команду сумма размеров растущих таблиц имеет порядок `N²`. При фиксированном пакете `b` аналогичный член порядка `N²/b`. На таблице без уникальных ограничений этот SQL-скан пропускается.

**Исправление и риск.** Использовать полный уникальный ключ и доступную изменяемую структуру текущего write-view. Проверять конфликт только для затронутых ключей, с общей картой входного пакета и явным набором заменяемых записей. Свести дублированную SQL/heap проверку к одной транзакционной операции по завершении переноса ограничений. Согласовать кодировку ключей, NULL, составные ключи, обновление самого ключа и устаревшие базы без индекса. `CREATE UNIQUE INDEX` и восстановление должны валидировать совместимость.

**Приёмка.** Для вставки одного ключа в 10 тыс./100 тыс./1 млн строк по построенному полному индексу нет чтения всех текущих строк, число посещений растёт как число затронутых ключей и высота дерева. Два конкурента на один ключ дают один успех. Прогнать смешанную замену ключей, NULL, повторное открытие и `TestUniqueConcurrentInsert`, `TestUniqueMutationPaths`, `TestUniqueCompositeIndexAfterReopen`.

```sh
rg -n 'enforceUniqueConstraintsReplacing|ReadCurrentRows|ValidateUniqueRows|existingPKs|pkIndex' server/internal/core/{executor/commands/dml,storage} -g '!**/*_test.go'
```

## ST-03 · Позиции живых строк требуют полного перестроения при UPDATE и DELETE

**Цепочка и доказательство.** `ReadRowsByPositions` и `collectMutationTargets` используют `ensurePosDirectory`. На холодном или инвалидированном справочнике он проходит `scanSlots`, накапливая `[]PageSlot` в heap-порядке. При UPDATE старый слот получает XMax и новая версия дописывается в хвост, а при DELETE остальные живые позиции сдвигаются. `mutateRows`, `UpdateRowsDirect`, `UpdateRowsVM` и `DeleteRowsVM` инвалидируют справочник и при наличии индексов вызывают `rebuildPositions`. Он декодирует все версии через `scanTuples`, собирает живые строки и пересоздаёт каждый индекс. `e.rowsToIndexable(rows)` вызывается внутри цикла индексов. B-tree при каждом `Rebuild` складывает записи, сортирует их, затем делает `tree.Get` и `ReplaceOrInsert`. После перестроения следующий lookup всё равно может материализовать справочник заново. [Справочник](../../server/internal/core/storage/page_engine_io.go#L109), [позиционное чтение](../../server/internal/core/storage/page_engine_io.go#L1012), [перестроение](../../server/internal/core/storage/atomic_write.go#L188), [B-tree](../../server/internal/core/index/btree.go#L261).

**Стоимость и условия.** Первое точечное чтение требует `O(P+V)` и `O(N)` физических адресов, прогретое — один fetch на совпавшую позицию плюс декодирование. Изменение одной строки с обычными индексами создаёт `O(P + V·W + I·N)` работы с хешами либо до `O(I·N log N)` на B-tree. Временная память включает `O(N·W)` строк, `O(N)` записей на промежуточное представление и новые индексные записи. Старые структуры могут оставаться в памяти до GC. Без индексов немедленное перестроение пропускается, повторная позиционная мутация всё ещё может построить справочник.

**Исправление и риск.** Перейти на стабильный `RowID` с локатором физической версии, обновлять только ключи изменённых строк. До миграции формировать `IndexableRow` один раз для всех индексов и считать отдельно инвалидирования и построения. Нужно согласовать стабильность идентификаторов с переносом версий в VACUUM, rollback, поколением таблицы, redo/undo и каскадным удалением. Нельзя смешивать прежние int-позиции с новыми идентификаторами.

**Приёмка.** В холодном и прогретом процессе замеряются `posDirectory_builds` и `index_rebuilds`. У одиночных индексных UPDATE/DELETE rebuild отсутствует, lookup неизменённого ключа после мутаций возвращает ту же строку. Сверить SELECT с эталонным полным сканом, составными индексами, SNAPSHOT, FK и повторным открытием после crash.

```sh
rg -n 'ensurePosDirectory|ReadRowsByPositions|invalidatePosDirectory|rebuildPositions|rowsToIndexable|func .*BTreeIndex.*Rebuild' server/internal/core/{storage,index} -g '!**/*_test.go'
```

## ST-04 · Пакетный UPSERT применяет физические изменения построчно

**Цепочка и доказательство.** `InsertCommand.executeUpsert` сначала читает все строки и в `applyUpsert` строит `conflictMap`. Затем для каждого изменения независимо вызывает `InsertRows` с одной строкой либо `UpdateRowsVM` с `positions=nil`. Последний на каждом кандидате копирует raw tuple в `copyMutationTuple`, а UPSERT-предикат заново декодирует её для проверки конфликтного ключа. Для совпадения Storage декодирует tuple ещё раз для `mutationTarget`. Каждый apply повторяет SQL-валидацию уникальности и может перестроить индексы. Все изменения остаются в одном `AtomicWrite`. [UPSERT](../../server/internal/core/executor/commands/dml/insert.go#L306), [applyUpsert](../../server/internal/core/executor/commands/dml/insert.go#L384), [цели мутации](../../server/internal/core/storage/page_engine_io.go#L1179).

**Стоимость и условия.** При `K` изменениях на существующих ключах получаем повторные проходы порядка `K·N`, дополнительные `K` сканов возрастающего `V` и до `K·I` перестроений. Пакет `DO NOTHING` со всеми конфликтами ограничен начальным сканом и построением карты. Пиковая память включает исходную и итоговую view, список изменений, кандидаты и индексные данные. Для одиночного UPDATE/DELETE без селективного индексного плана путь `collectMutationTargets` также копирует каждую проверяемую версию `O(N·W)` байтов суммарно, даже если итоговый набор мал.

**Исправление и риск.** Собирать конечный набор модификаций с локаторами и атомарно применять его через пакетный интерфейс storage. Для тела предиката, безопасного для VM, использовать raw tuple до выделения копии; пользовательские подзапросы должны оставаться вне удержания heap-страницы. Проверять ключи и FK на согласованной конечной view. Повтор ключа входного пакета, изменение conflict key, неоднозначное совпадение и abort в середине остаются трудными случаями.

**Приёмка.** Для `K=1,100,1000` с постоянным размером таблицы число больших сканов и перестроений не растёт вместе с `K`. Проверить смесь INSERT/UPDATE/DO NOTHING, подсчёт затронутых строк и отказ между двумя физическими изменениями. Сверить с `upsert_storage_test.go` и `atomic_wal_test.go`.

```sh
rg -n 'executeUpsert|conflictMap|range mutations|UpdateRowsVM\(|copyMutationTuple|collectMutationTargets' server/internal/core/{executor/commands/dml,storage} -g '!**/*_test.go'
```

## ST-05 · TRUNCATE и оперативный rollback имеют стоимость проходов по heap

**Цепочка и доказательство.** `TruncateCommand.Execute` проверяет ссылки и вызывает `writeBatch.TruncateTable`, который вызывает `DeleteRowsVM` с `nil` для позиций, предиката и callback. В результате собираются и декодируются все текущие строки, на каждую пишется `OpPageDelete`, затем отдельным циклом применяется XMax. `AtomicWrite` при ошибке вызывает `writeBatch.rollback`. `undoTable` проходит каждую страницу затронутой таблицы и сопоставляет XID, затем `rebuildPositions` делает второй проход даже при отсутствии индексов. `touch` регистрирует таблицу до вызова основной операции. Ошибка валидации после `touch` способна запустить полный проход, хотя запись ещё не изменена. [TRUNCATE](../../server/internal/core/executor/commands/dml/merge.go#L26), [storage TRUNCATE](../../server/internal/core/storage/page_engine_io.go#L850), [DeleteRowsVM](../../server/internal/core/storage/page_engine_io.go#L1360), [undo](../../server/internal/core/storage/atomic_write.go#L139).

**Стоимость и условия.** TRUNCATE имеет `O(P+V+N·W)` работы и `O(N·W)` временной памяти, `N` WAL-записей плюс commit и прежние версии на диске. При индексах добавляется проход перестроения. При ошибке физического batch по каждой отмеченной таблице выполняются `O(P+V·W)` и перестроение существующих индексов. Логический `ROLLBACK` до COMMIT, когда изменения только буферизованы, проходит другой путь.

**Исправление и риск.** Упростить передаваемые цели DELETE без callback и декодирования строки. Для rollback вести точный перечень изменённых `(table generation,page,slot)` с прежними заголовками, не включая таблицы без физической записи. Долгосрочно реализовать атомарную смену поколения для TRUNCATE и удержание прошлого heap до завершения снимков, с явной совместимостью старых журналов. Преждевременное повторное использование адреса ломает W6.

**Приёмка.** Для TRUNCATE 10 тыс./100 тыс./1 млн снять WAL records/bytes и peak RSS. При единичной ошибке физического DML работа undo после изменения зависит от числа изменённых страниц. Crash до и после решения, активный снимок, повторное имя таблицы и два последовательных открытия сохраняют ожидаемую видимость и соседние таблицы. Проверить `TestAtomicTruncate`, `TestLegacyTruncateRecovery`, `TestRecoveryRestartAfterLegacyTruncate`.

```sh
rg -n 'TruncateCommand|func .*TruncateTable|func .*undoTable|func .*touch\(|range b.touched|OpPageDelete' server/internal/core/{executor/commands/dml,storage} -g '!**/*_test.go'
```

## ST-06 · Snapshot, overlay и история обходят физические версии целиком

**Цепочка и доказательство.** `ReadBaseRows` направляет удержанный `TxSnapshot` в `ReadRowsAsOf`. `SelectCommand.Execute` и `executeSimpleSelect` ограничивают позиционный индекс текущим чтением вне явной транзакции. `readRowsVMLock` держит табличный `RLock`, обходит все страницы и слоты и применяет `visibleAt` по XID. Видимые строки добавляются в `[]Row`. При явной транзакции `applyTxOverlay` после чтения базы получает весь `ReadOps`, копирует массив строк при наличии подходящих операций и для UPDATE/DELETE снова обходит view. `Transaction.ReadOps` при spill заново читает и декодирует весь файл, в том числе перед обрезкой `OverlayOpLimit`. `BeginAt` для RR/SERIALIZABLE копирует все версии таблиц, а `Manager.begin` для любого уровня копирует набор активных ID. [SQL snapshot](../../server/internal/core/executor/types/types.go#L156), [позиционный путь](../../server/internal/core/executor/commands/sel/select.go#L651), [scan](../../server/internal/core/storage/page_engine_io.go#L925), [overlay](../../server/internal/core/executor/tx_overlay.go#L39), [spill](../../server/internal/core/txmanager/manager.go#L386), [BEGIN](../../server/internal/core/txmanager/snapshot.go#L44).

**Стоимость и условия.** Даже `WHERE id = const` в явной транзакции может выполнять `O(P+V+N_visible·W)` с памятью `O(N_visible·W)`. После `m` буферизованных UPDATE/DELETE повторное чтение может дополнительно проверить до `m·N_visible` строк без учёта подзапросов. При включённом spill каждый проход создаёт память на все операции и их данные. BEGIN стоит `O(A+T)` времени и памяти для RR/SERIALIZABLE, где `A` — активные транзакции и `T` — число записей версий таблиц. Это стоимость активных транзакций, а прежняя утечка T1 относится к исправленной ошибке. Накопление старых версий повышает `V` при постоянном `N`.

**Исправление и риск.** Ввести версионный поиск по индексному ключу и write-set с прямым доступом по `RowID`. Для простых предикатов применять raw VM до декодирования, сохранив полный путь для выражений с подзапросом. Читать spill порциями с адресацией операций по таблице и префиксу. Для BEGIN использовать общую неизменяемую ревизию каталога или историю версий с очисткой по горизонту, если тест подтверждает значимый `O(A+T)`. Требуется сохранить read-your-writes, AS OF, SAVEPOINT, READ COMMITTED, REPEATABLE READ и консервативную SERIALIZABLE.

**Приёмка.** Точечное чтение в прогретом RR посещает ограниченное число версий одного ключа при 10 тыс./100 тыс./1 млн строк. Повторный SELECT после большого spill не материализует все нерелевантные операции. Сверить с `TestBeginSnapshotAcrossReadPaths`, `TestReadCommittedStatementSnapshot`, `TestInsertSelectCapturesOwnRowsAtStatementSnapshot` и сценарием долгого снимка поверх VACUUM.

```sh
rg -n 'ReadBaseRows|ReadRowsAsOf|ReadRowsByPositions|visibleAt|func .*ReadOps|OverlayOpLimit|BeginAt|range m.ActiveTxs' server/internal/core/{executor,storage,txmanager} -g '!**/*_test.go'
```

## ST-07 · FK проверяются полными чтениями и повторным обходом схем

**Цепочка и доказательство.** `EnforceForeignKeysOnInsert` читает полный parent через `readForeignKeyParent` для каждого FK. `validateForeignKeysAfterUpdate` проверяет исходящие ключи, перебирает все схемы таблиц для входящих и при необходимости материализует `before` и `after`. `validateRemovedParentKeys` строит множества ключей до и после. `PlanCascadeDeletes` перебирает схемы, загружает дочернюю таблицу при первом обращении и держит для каждого ребра FK локальную карту `childByKey`. Для буферизованного DELETE выстраивает план в SQL-операторе, а COMMIT применяет изменения с повторной проверкой. [INSERT FK](../../server/internal/core/executor/types/catalog.go#L81), [UPDATE FK](../../server/internal/core/executor/types/foreign_key_update.go#L13), [DELETE FK](../../server/internal/core/executor/types/delete_plan.go#L35), [DELETE](../../server/internal/core/executor/commands/dml/delete.go#L53), [COMMIT](../../server/internal/core/executor/commands/tx/tx.go).

**Стоимость и условия.** INSERT с FK посещает страницы и версии родителей и строит ключи для всех их живых строк при каждой команде. UPDATE и DELETE дополнительно имеют член `O(T + sum(прочитанных страниц и версий))` по базе с `T` таблицами. DELETE хранит прочитанные дочерние строки, карты для задействованных связей и план позиций. При множественных ссылках на одну таблицу повторное чтение внутри `PlanCascadeDeletes` уже устранено через `rowsByTable`, но построение ключей остаётся на каждую связь. Стоимость возрастает от большого FK-графа даже при небольшом итоговом наборе изменений.

**Исправление и риск.** Поддерживать обратный FK-каталог с каталоговой ревизией и опираться на полный уникальный индекс родителя. Для FK дочерних строк искать небольшую дельту по соответствующему составному индексу, со сканом для старой схемы без применимого индекса. Сохранить read-your-writes и атомарность при самоссылках, циклах, нескольких ссылках и совпадении CASCADE с RESTRICT.

**Приёмка.** Точечная вставка проверяет только родительские ключи. Для удаления родителя с `M` детьми число посещённых целевых строк зависит от `M`, если есть полный индекс дочернего ключа. Проверить SQL-тесты `foreign_key_update_test.go`, `foreign_key_delete_test.go`, `fk_durability_test.go`, включая spill, SAVEPOINT, повторы каскада и crash.

```sh
rg -n 'EnforceForeignKeysOnInsert|validateForeignKeysAfterUpdate|validateRemovedParentKeys|PlanCascadeDeletes|childByKey|readForeignKeyParent' server/internal/core/executor -g '!**/*_test.go'
```

## ST-08 · Пакетный INSERT делает работу на каждую строку и ремап на каждую новую страницу

**Цепочка и доказательство.** `CopyFromCommand.executeLocked` читает файл целиком, нормализует собранные строки и вызывает `InsertRows`. `insertRowsInternal` нормализует снова, хранит весь `[][]byte`, вызывает `appendTuplesLocked` и обновляет индексы. `appendTuplesLocked` на каждой строке заново берёт page lock, pin и unpin последней страницы, копирует `before := *pg` для восстановления при ошибке WAL и пишет одну WAL-запись. `HeapFile.AllocatePage` делает `Stat` и пишет начальную страницу. На Unix `mmapFile.WriteAt` при росте файла делает `Truncate`, `Munmap` и новый `Mmap` на весь текущий сегмент. Windows использует другой wrapper. [COPY](../../server/internal/core/executor/commands/dml/copy.go#L70), [append](../../server/internal/core/storage/page_engine_io.go#L322), [AllocatePage](../../server/internal/core/storage/heap/heapfile.go#L337), [Unix mmap](../../server/internal/core/storage/heap/mmap_unix.go#L46).

**Стоимость и условия.** На входном пакете `O(K·W)` одновременно для разобранных строк и закодированных tuples, плюс `O(K)` локаторов. Исходная реализация делает копию 8 КиБ на попытку вставки в страницу и примерно одну цепочку операций роста файла на новую страницу. Remap изменяет диапазон виртуального отображения, из этого нельзя вывести копирование всего сегмента при каждом росте. Во вновь созданной базе и для широких строк относительная частота page allocate выше. После VACUUM свободные байты на средних страницах не используются этим append-путём.

**Исправление и риск.** Порционно кодировать и загружать COPY в пределах одного физического решения с ограниченным буфером. На уровне append удерживать текущую страницу для группы строк, сохраняя физические адреса и достаточное undo при отказе. Расти экстентами с отдельным учётом реально выделенных страниц и исключением расхождения с recovery и проверкой контрольных сумм. Claim свободных слотов допустим только после учёта поколения и разрешённого горизонта повторного использования.

**Приёмка.** Считать bytes allocated, tuple/page, remap/new page и WAL writes на 10 тыс./100 тыс./1 млн. При росте экстентами `Mmap` растёт с числом экстентов, а не с числом выделенных страниц. Проверить отказы в середине пакета, край страницы и 1 ГиБ сегмента, широкую строку, повторный запуск и две последовательные проверки WAL recovery.

```sh
rg -n 'readCopyData|CoerceRowViaEval|tuples :=|before := \*pg|AllocatePage|func .*WriteAt|unix.Mmap|unix.Munmap' server/internal/core/{executor/commands/dml,storage} -g '!**/*_test.go'
```

## ST-09 · Глобальная блокировка buffer pool охватывает тяжёлые операции I/O

**Цепочка и доказательство.** `BufferPool.FetchPage` держит `bp.mu` даже во время `HeapFile.ReadPage`, проверки контрольной суммы и `evict`. На вытеснении грязной страницы `evict` под той же блокировкой вызывает `WAL.Flush()` и `WritePage`. `WAL.Flush` всегда вызывает `syncLocked`. `FlushAll` держит `bp.mu` во время WAL Sync и записи всех грязных кадров. `scanTuplesRaw` и `scanTuples` запускают prefetch на окна по 16 страниц. `PrefetchPages` выполняет `ReadPage` вне `bp.mu`, но нет singleflight между ним и `FetchPage`, поэтому при гонке возможны два чтения одной страницы. Prefetch помещает страницы в тот же clock-sweep cache и на заполнении может вытеснить рабочий набор. [FetchPage](../../server/internal/core/storage/buffer_pool.go#L94), [evict](../../server/internal/core/storage/buffer_pool.go#L269), [FlushAll](../../server/internal/core/storage/buffer_pool.go#L339), [PrefetchPages](../../server/internal/core/storage/buffer_pool.go#L483), [WAL.Flush](../../server/internal/core/wal/wal.go#L1002).

**Стоимость и условия.** Средний hit имеет `O(1)` поиск и два коротких lock-участка на pin/unpin. На miss стоимость блокировки включает чтение страницы, потенциальный обход `O(C)`, Sync и запись. Flush обходит `C` кадров. При нагрузке выше ёмкости пула повторные dirty eviction создают Sync даже при уже долговечной странице. Эффект сильнее при малом пуле и конкуренции сетевого запроса с служебными задачами. Увеличение пула помогает до лимита RSS и увеличивает цену операций с полным обходом кадров.

**Исправление и риск.** Отделить выбор/резервирование кадра от I/O, объединять конкурентные miss одного `PageID` и проверять поколение при публикации загруженного кадра. Для сканов использовать отдельную политику admission. Пакетно сбрасывать грязные страницы по настоящей write sequence WAL. Сейчас `lastModifiedLSN` получает XID или 0 в части DML, поэтому его нельзя использовать как достаточное доказательство durability. Ошибки Sync, pin, повторное загрязнение при записи, служебные операции и инвалидирование поколения требуют отдельных тестов.

**Приёмка.** При искусственно медленном чтении или WAL Sync прогретый hit другой страницы не ждёт завершения I/O. При параллельном miss одного `PageID` выполняется одно чтение. В сценарии с малым `C` снять hit/miss, dirty evictions и WAL Sync на физическую страницу. `buffer_pool_wal_test.go` должен сохранить порядок WAL-before-data и корректную реакцию на ошибку Sync.

```sh
rg -n 'func .*FetchPage|func .*evict\(|func .*FlushAll|func .*PrefetchPages|lastModifiedLSN|func .*Flush\(' server/internal/core/{storage,wal} -g '!**/*_test.go'
```

## ST-10 · WAL пакует Sync по числу записей, но пишет каждую запись отдельно

**Цепочка и доказательство.** `WAL.OpenFile` задаёт `SyncBatchSize=64`. Для каждого физического `OpPageInsert` и `OpPageDelete` `AppendWithTx` под `w.mu` формирует payload и record, вычисляет CRC и вызывает один `File.Write`. `maybeSyncLocked` вызывает Sync при достижении 64 записей независимо от размера SQL-пакета. После data-записей `AppendCommitSync` отдельно пишет решение и ждёт `syncUpTo`. Этот путь не обнуляет `syncCounter`, поэтому диапазон пакетного Sync учитывает часть записей, уже покрытых предыдущим commit. `EnableGroupCommit` и `EnableWriteBehind` присутствуют, но нормальный SQL-путь использует `AppendWithTx` и `AppendCommitSync`, а не эти очереди. [OpenFile](../../server/internal/core/wal/wal.go#L558), [AppendWithTx](../../server/internal/core/wal/wal.go#L635), [Sync](../../server/internal/core/wal/wal.go#L745), [writeLocked](../../server/internal/core/wal/wal.go#L875), [очереди](../../server/internal/core/wal/group_commit.go#L14).

**Стоимость и условия.** Для INSERT `K` data writes и решение, для UPDATE две data-записи на версию и решение. Запись несёт 38 байт общего framing плюс свой payload. Для большой команды с WAL число промежуточных Sync порядка `K/64` для INSERT даже при одном решении, если нет иных сбросов. Для серии мелких commits возможны Sync из двух механизмов на близких префиксах. При загруженном пуле добавляется Sync от dirty eviction. Существенность определяется устройством и ценой durable sync.

**Исправление и риск.** Ввести ограниченное пакетирование записей или `writev` с сохранением формата и атомарной обработки короткой записи. Учитывать уже устойчивую `writeSeq`; отслеживать байты, глубину префикса, причины Sync и задержку. Любое сокращение промежуточных Sync требует доказательства, что страницы не достигнут heap раньше своего WAL, `on` ждёт решение, а short-write и uncertain commit сохраняют прежнюю семантику.

**Приёмка.** Через `wal.OpenFile` посчитать вызовы `Write/Sync`, байты WAL, процент syncs по причине и изменение p95 при фиксированном режиме `on`. Обрыв под `File.Write`, Sync посреди batch и Sync решения сохраняет свойства `TestAtomicCommitSync`, `TestAtomicInsertSyncFailureRecovery`, W3/W4 и тестов короткой записи.

```sh
rg -n 'SyncBatchSize|maybeSyncLocked|func .*writeLocked|AppendCommitSync|syncUpTo|EnableGroupCommit|EnableWriteBehind' server/internal/core/{storage,wal} server/cmd server/vaultdb.go -g '!**/*_test.go'
```

## ST-11 · Полный checkpoint и периодический autosave ставят I/O на путь записи

**Цепочка и доказательство.** Сетевой сервер раз в 30 с вызывает `CheckpointLoop` → `checkpointWithSync`. Под эксклюзивными `checkpointMu` и `e.mu` `checkpointLockedWithSync` выполняет `FlushAll`, `HeapFile.SyncSegments` для всех открытых таблиц, Sync каталогов и WAL marker, запись полного бинарного и JSON-каталога, затем WAL truncate. На Unix segment Sync делает `Msync(MS_SYNC)` и `file.Sync`. Даже при чистой таблице сегменты и каталоги участвуют в барьере. Между checkpoint `markCatalogDirty` самостоятельно запускает `saveCatalogLocked` на каждые 100 вызовов, включая горячий путь DML. [checkpoint](../../server/internal/core/storage/page_engine.go#L773), [syncDataLockedWith](../../server/internal/core/storage/page_engine.go#L845), [saveCatalogLockedWith](../../server/internal/core/storage/page_engine.go#L914), [mmap Sync](../../server/internal/core/storage/heap/mmap_unix.go#L68), [интервал](../../server/cmd/vaultdb-server/main.go#L45).

**Стоимость и условия.** Стоимость паузы включает `O(C)`, запись грязных страниц, Sync по числу всех открытых heap-сегментов и каталогов, сериализацию двух каталогов и WAL Sync/truncate. При большой активной базе задержка операции зависит от работы других таблиц. Фоновый checkpoint конкурирует с полными SQL-сканами и писателями, а pinned dirty frame может вернуть `ErrPagePinned` до публикации checkpoint и повторить работу на следующем тике. Отдельно autosave даёт периодический всплеск работы и выделений, зависящий от размера каталогов и коллекции `TxTimes`.

**Исправление и риск.** Ввести грязные поколения сегментов и каталогов, учёт фактически синхронизированного WAL-префикса и этапы подготовки вне эксклюзивной секции. Рассмотреть фоновый preflush и короткую публикацию устойчивого префикса. Удалять WAL только после подтверждения полного набора зависимых записей и metadata rename. Данные W1/W3 получены на полном барьере, простая его отмена или использование текущих XID как смещений опасны для потери данных.

**Приёмка.** Отдельно измерять wait/hold checkpoint, dirty pages, сегменты, Sync каталогов, WAL durable prefix и p95/p99 DML при 0/1/многих грязных сегментах. В варианте с чистыми таблицами Sync зависит от изменившихся файлов. Повторить `TestCheckpointWriterCrash`, `TestCheckpointSyncFailureRetainsWAL`, ошибки marker/catalog/truncate и crash на границе заполненного сегмента heap.

```sh
rg -n 'checkpointInterval|checkpointLockedWithSync|syncDataLockedWith|saveCatalogLockedWith|catalogAutoSaveInterval|ErrPagePinned|func .*SyncSegments|MS_SYNC' server/cmd server/internal/core/storage -g '!**/*_test.go'
```

## ST-12 · Autovacuum декодирует все строки, а VACUUM сохраняет прежний диапазон страниц

**Цепочка и доказательство.** Сетевой `main` запускает `AutoVacuum` с интервалом 1 мин и порогом 20%. `checkAndVacuum` перечисляет базы и таблицы. `TableVersionStats` под `e.mu.RLock` использует `scanTuples`, хотя потребляет только `deletedTx`. При превышении порога `PageStorageEngine.vacuum` под эксклюзивными `checkpointMu`, `e.mu` и `t.mu` выполняет полный checkpoint. Затем фильтрует версии по горизонту, копирует удержанные tuples и пишет одну новую страницу на каждый исходный `pid` независимо от числа удержанных слотов. `installHeap` синхронизирует staging, переключает каталоги и инвалидирует кадры. [autovacuum](../../server/internal/core/storage/autovacuum.go#L56), [статистика](../../server/internal/core/storage/page_engine_vacuum.go#L227), [VACUUM](../../server/internal/core/storage/page_engine_vacuum.go#L23), [installHeap](../../server/internal/core/storage/heap_replace.go#L208).

**Стоимость и условия.** Каждый опрос делает `O(sum(P+V·W))` и выделяет объекты при декодировании версий. Полный VACUUM добавляет checkpoint, `O(P·pageSize+V)` на чтение и перепись, временный shadow примерно того же размера по heap page count, Sync и холодный пул целевой таблицы. Аллокатор `appendTuplesLocked` использует только хвост. Очищенное место в середине остаётся вне пути будущих вставок. Простой случай `rowsAfter=0` всё ещё пишет страницу для каждого `pid`. `VacuumStats.DurationMs` засчитывается после предварительного checkpoint и не равен SQL wall-time. При старом снимке статистика может снова превысить порог за счёт версий, которые текущий VACUUM ещё не вправе удалить.

**Исправление и риск.** Учитывать оценки живых/мёртвых и reclaimable версий при мутации. Перепроверять raw-заголовки выборочно и планировать VACUUM по горизонту. Для уменьшения файла уплотнять живые версии между страницами в новом поколении heap или учитывать свободное место через FSM. Полное уплотнение требует сохранить порядок/идентификаторы индексов, старые версии для снимка и устойчивое переключение без replay устаревших адресов.

**Приёмка.** На таблице с 0%, 25% и 90% удалённых версий собрать заголовки/декодирования за автопросмотр, байты temp/heap, страницы после очистки и длительность целиком. При 90% освобождаемого объёма heap или потребность в будущих allocate заметно уменьшается. Проверить старый RR-снимок, crash до/после rename, индексы и `heap_replace_crash_test.go`.

```sh
rg -n 'NewAutoVacuum|checkAndVacuum|TableVersionStats|checkpointLocked\(|shadowHF.WritePage|OldestSnapshotXID|installHeap\(' server/cmd server/internal/core/storage -g '!**/*_test.go'
```

## ST-13 · Recovery повторно читает журнал и затем полностью проходит heap

**Цепочка и доказательство.** `WAL.OpenFile` вызывает `scanAndTruncate`, который последовательно читает файл. `recoverFromWAL` делает ещё `AnalyzeTransactions`, затем `redoPhase` и `undoPhase` через два `ReplayCurrentHeaps`. Каждый `replay` копит все `Entry` и отдельные `Payload` перед callback. Карта последних legacy TRUNCATE определяется позицией операции в журнале. `redoInsert`, `redoDelete`, `undoInsert` и `undoDelete` работают с целой heap-страницей на каждый row record. `redoInsert` пропускает совпавший slot. После replay следуют `syncDataLocked`, `recalculateCatalog` с декодированием всех версий и `restoreIndexes`, который повторно читает и декодирует таблицы с индексами. Этот хвост выполняется и при пустом WAL. [WAL Open](../../server/internal/core/wal/wal.go#L558), [Replay](../../server/internal/core/wal/recovery.go#L417), [recoverFromWAL](../../server/internal/core/storage/page_engine.go#L217), [redoInsert](../../server/internal/core/storage/page_engine.go#L487), [каталог](../../server/internal/core/storage/page_engine.go#L329), [индексы](../../server/internal/core/storage/page_engine_index.go#L76).

**Стоимость и условия.** До четырёх чтений всего WAL на нормальном запуске с журналом. Два раза выделяются `O(B+R)` объектов/данных для replay, хотя redo и undo выполняются последовательно. Рабочий пик также может включать обе группы до очередного GC. Page read и возможный write на запись ведут к `O(R·8 КиБ)` работы с страницами для физических операций даже при плотном размещении на одной странице, кроме пропущенных операций. После WAL есть `O(sum(P+V·W))` на каталог, повторное сканирование индексированных таблиц и построение индексов с `O(N·W)` временной памятью на таблицу. При запуске с остатком только служебных записей измеряется главным образом постоянная и heap/index часть, а не массовый redo/undo.

**Исправление и риск.** Обрабатывать журнал потоком с независимым reader и ограниченным окном, собрать в анализе решения и offsets последнего legacy TRUNCATE. Сохранить одинаковую последовательность обработки по позиции файла и fail-closed при ошибках. Для страниц объединять последовательные записи одного поколения, сохранив идемпотентность и тестируемые точки повторного прерывания. Для каталога сначала использовать raw XID/слоты без материализации строк, в перспективе использовать проверенный устойчивый snapshot метаданных или индексных структур.

**Приёмка.** Независимые сценарии чистого старта, committed WAL и незавершённых transactions с одинаковым heap. Отдельные счётчики bytes/passes, page read/write, время анализа/redo/undo/построения индекса и peak RSS. При росте `B` пиковая память потокового replay зависит от окна и метаданных, а не от всех payload. Проверить `TestRecoveryRestartAfterLegacyTruncate`, crash внутри undo и второе открытие, ошибки открытия индекса и несовместимые метаданные W8.

```sh
rg -n 'scanAndTruncate|AnalyzeTransactions|ReplayCurrentHeaps|entries = append|func .*redoInsert|func .*undoDelete|recalculateCatalog|restoreIndexes|func .*loadIndexes' server/internal/core/{storage,wal} -g '!**/*_test.go'
```

## ST-14 · Изменение формата строки материализует полную копию таблицы

**Цепочка и доказательство.** `AlterTableAddColumn` и `AlterTableDropColumn` вызывают `rewriteTable` под каталоговой и checkpoint блокировками. `rewriteTable` выполняет checkpoint, сканирует и декодирует версии, собирает преобразованные `[]Row`, отдельно кодирует все новые tuples, пишет shadow со своим буфером и строит индексы. `publishTableMetadata` для изменений без смены формата использует hard link, а при отказе копирует и синхронизирует каждый heap-файл. [rewriteTable](../../server/internal/core/storage/page_engine_alter.go#L80), [ADD/DROP COLUMN](../../server/internal/core/storage/page_engine_alter.go#L217), [publishTableMetadata](../../server/internal/core/storage/page_engine_alter.go#L449).

**Стоимость и условия.** Преобразование формата вызывает `O(P+V·W+N·W+стоимость построения индексов)`. Пик памяти включает полную декодированную и закодированную новую таблицу. Старый и новый heap одновременно занимают диск до устойчивой публикации. Metadata-only операция на файловой системе без hard link также содержит I/O порядка размера heap. Текущая проверенная граница W5 отмечает потерю истории старой схемы при ADD/DROP, которая требует отдельной семантики.

**Исправление и риск.** Стримить преобразованные строки в shadow небольшим окном и создавать индексы по этому же проходу. Сохранять длительную атомарную публикацию отдельно от подготовки через закреплённый исходный снимок и контролируемую догоняющую дельту. Устойчивость поколения, совместимость старых снимков и оценка требуемого места на диске обязательны перед сокращением барьера.

**Приёмка.** ADD/DROP с широкой строкой на 100 тыс./1 млн показывает ограниченную дополнительную память помимо самих новых индексов. Проверить версионность схемы, два открытия, несколько сегментов, отказ при переключении и вариант metadata-only без hard links.

```sh
rg -n 'func .*rewriteTable|rows := \[\]Row|tuples :=|rewrittenIndexes|func .*publishTableMetadata|os.Link|io.Copy' server/internal/core/storage/page_engine_alter.go
```

## Сопоставление с основным прогоном

Источник чисел — [matrix.log](results/matrix.log), сценарии и единицы — [performance_audit_test.go](../../server/internal/core/storage/performance_audit_test.go). В основном прогоне `SEED` использует прямой `InsertRows` с WAL и пакетами 10 тыс. строк в таблицу без PK/FK/UNIQUE. Пробы SQL выполняются в процессе через `Session.Parse/Execute`. `lookup_fetch` — вызов storage `IndexLookup` и `ReadRowsByPositions` в обход SQL. `AuditCold` сбрасывает buffer pool и справочник позиций. Состояние кеша ОС не сбрасывалось. Эти условия исключают сетевую задержку и фоновый autovacuum из результатов. [scale.log](results/scale.log) — предварительный прогон с другим числом повторений.

| Проба | 10 тыс. | 100 тыс. | 1 млн | Условия |
|---|---:|---:|---:|---:|---|
| `SEED`, wall / WAL Sync | 750,20 мс / 157 | 6 372,95 мс / 1 573 | 64 258,84 мс / 15 725 | Пакет 10 тыс. амортизирует решение, а промежуточные Sync остаются. |
| `index_cold`, один запрос | 0,457 мс | 1,642 мс | 13,096 мс | Кадры в пуле выросли с 0 до 55, 541 и 5 406 соответственно. |
| `lookup_fetch`, среднее | 298 нс | 311 нс | 387 нс | Прогретые lookup и heap fetch для одной строки. |
| `index_miss`, среднее | 1,202 мс | 9,318 мс | 98,401 мс | Промах по ключу на этом SQL-пути приводит к обходу таблицы. |
| `update`, среднее / аллокации на операцию | 9,883 мс / 6,13 МБ | 55,221 мс / 63,34 МБ | 640,343 мс / 664,72 МБ | Таблица с B-tree. В серии 36, 12 и 2 операции. |
| `delete`, среднее / аллокации на операцию | 8,873 мс / 6,13 МБ | 53,606 мс / 63,47 МБ | 663,555 мс / 672,73 МБ | Аллокации включают перестроение и измерены в суммарных байтах на операцию. |
| `checkpoint`, одна операция | 31,791 мс | 31,657 мс | 31,289 мс | Раздельные наблюдения при разных состояниях данных. |
| `vacuum`, одна операция | 71,384 мс | 79,473 мс | 233,585 мс | Операция включает предварительный checkpoint. |
| `OPEN`, одно открытие | 39,946 мс | 88,514 мс | 707,725 мс | После checkpoint и VACUUM. В логе `replayed=0` для трёх размеров. |

На 1 млн строк `read_parallel` дал 3 159, 3 112, 3 166 оп/с при 1, 4 и 8 клиентах. p50 на клиента составил 0,296, 1,207, 2,390 мс. Это наблюдение согласуется с барьером ST-01. Оно относится к общему manager и прогретому индексному чтению.

Проверка диапазона на каждом объёме дала 19 и 199 строк после scan и 12 и 113 после построения индекса для границ 20 и 200. Эти результаты нельзя использовать для сравнения скорости эквивалентных запросов. Причина в строковом порядке ключей и маршрутизации диапазонов. [Аудит SQL, индексы и сравнения](SQL.md).
