[![deps.dev](https://img.shields.io/badge/deps.dev-insights-4c8dbc)](https://deps.dev/go/github.com%2Fgoloop%2Fimap) [![License](https://img.shields.io/badge/license-MIT-brightgreen)](https://github.com/goloop/imap/blob/master/LICENSE) [![Go Reference](https://img.shields.io/badge/godoc-reference-blue)](https://pkg.go.dev/github.com/goloop/imap) [![Stay with Ukraine](https://img.shields.io/static/v1?label=Stay%20with&message=Ukraine%20%E2%99%A5&color=ffD700&labelColor=0057B8&style=flat)](https://u24.gov.ua/)

# imap

Клієнт і сервер IMAP для Go з TLS від початку з'єднання, доступом через UID, підтримкою IDLE та потоковим читанням частин MIME.

## Можливості

- Сервер IMAP4rev1 з увімкненням IMAP4rev2 за запитом та окремим Store для кожного сеансу.
- Сталі UID та відповіді UIDPLUS для APPEND, COPY і MOVE.
- Читання заголовків, структури MIME, окремих частин і діапазонів байтів без завантаження цілого листа в пам'ять.
- Читання розмірів і діапазонів байтів декодованих вкладень через BINARY в IMAP4rev2.
- Пакетне читання точних заголовків для пошуку та ENVELOPE через необов'язковий HeaderStore.
- Ключі сортування i;unicode-casemap за RFC 5051 з побайтовим порівнянням для некоректного UTF-8.
- Пошук за правилами I18NLEVEL=1 з побайтовим порівнянням для невідомих кодувань.
- Статистика виконання команд без даних входу та вмісту листів.
- CONDSTORE і QRESYNC для синхронізації після автономної роботи зі сховищем версій.
- Посторінкове читання результатів через PARTIAL, ESORT і діапазони UID FETCH.
- SORT, SORT=DISPLAY і THREAD зі спільним обробником базової теми.
- Побудова діалогів за References та In-Reply-To навіть за відсутності частини листів.
- Вкладені умови SEARCH, ESEARCH і збережені результати, STORE, IDLE, службові папки й міжнародні назви.
- Одержання підписок, дочірніх папок, лічильників та розмірів за один запит.
- Поступова синхронізація через захищене з самого початку з'єднання чи обов'язковий STARTTLS з перевіркою сертифіката та можливістю обрати IMAP4rev2.

## Встановлення

```sh
go get github.com/goloop/imap
```

```go
import "github.com/goloop/imap"
```

Потрібен Go 1.26 або новіший. Для кодувань і нормалізації Unicode використовується `golang.org/x/text`.

## Швидкий старт

```go
package main

import (
    "fmt"

    "github.com/goloop/imap"
)

func main() {
    wire := imap.EncodeMailbox("Archive/Пошта & work")
    name, err := imap.DecodeMailbox(wire)
    if err != nil {
        panic(err)
    }
    fmt.Println(wire, name)
}
```

## Документація

- [DOC.md](DOC.md) / [DOC.UK.md](DOC.UK.md)
- [pkg.go.dev/github.com/goloop/imap](https://pkg.go.dev/github.com/goloop/imap)
- [CHANGELOG.md](CHANGELOG.md)

## Як долучитися

Перед змінами перевірте `go test -race ./...`, `go vet ./...` та `gofmt -l .`.

## Ліцензія

MIT - [LICENSE](LICENSE).

## Реліз v1.1.0

Додано APPENDLIMIT, коректну зупинку та відмови на літерали без розриву сеансу, синхронізація стала в кілька разів дешевшою.
