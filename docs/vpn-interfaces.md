# Независимые WG/AWG-интерфейсы

Панель QUIC Lab управляет несколькими локальными входящими WireGuard и AmneziaWG 1 интерфейсами. Каждый интерфейс — отдельный процесс `quic-lab-vpn` в собственном Linux network namespace. Движок закреплён в go.mod (amneziawg-go); в режиме WG обфускация отключена, используются стандартные заголовки 1/2/3/4. Совместимость проверяется обычным WireGuard ядра Linux.

Существующие `awg`, `ql-awg0`, VLESS и исходящий транзит `ql-exit0` сохраняют свой путь управления. Новые интерфейсы используют маршруты хоста через выделенный veth; они не подключаются автоматически к server-exit policy. Это локальное управление: размещение панели и управляемых движков на разных серверах в этот протокол не входит.

## Установка и панель

Нужны Linux/systemd, Python 3, iproute2, iptables, procps, libnss-systemd и `/dev/net/tun`. Модуль WireGuard ядра серверному worker не требуется. Основная установка QUIC Lab должна уже работать с `data_dir=/var/lib/quic-lab`. Поддерживаются существующий DynamicUser `quic-lab` и статическая учётная запись с тем же именем. Установщик не меняет владельца существующих данных.

Из распакованного нового серверного архива от root:

```sh
python3 install-vpn-control.py
```

Это устанавливает локальный привилегированный broker. Панель обращается к его Unix socket; broker проверяет UID через SO_PEERCRED и выполняет только фиксированные операции с проверенными определениями интерфейсов. Установка broker не запускает VPN-интерфейсы.

Откройте раздел **WG / AWG**:

1. Создайте интерфейс или загрузите `wg0.json` для предварительной проверки импорта.
2. Задайте публичный endpoint, внутренний адрес сервера, уникальную служебную /30, DNS, MTU, маршруты и keepalive. При импорте эти значения нужно сверить с исходной системой.
3. После создания/импорта нажмите **Применить и запустить**. Создание ключей и запуск сервиса — разные операции.
4. Добавляйте подключения, скачивайте `.conf`, показывайте QR, включайте и отключайте peers. Статистика обновляется каждые 5 секунд. Изменения peers worker читает каждую секунду; подтверждение применения показано отдельно от сохранения.

Stop останавливает worker и его сеть, сохраняя ключи и настройки. Apply применяет сохранённые настройки через установщик с проверкой готовности и откатом. Restart повторно запускает ранее применённую конфигурацию; после изменения настроек сначала используйте Apply. Операция может занимать несколько минут. Если соединение с панелью прервалось, проверьте состояние перед повтором: транзакция может ещё завершаться. Изменения DNS, endpoint, MTU, маршрутов и keepalive не обновляют уже выданные клиентские файлы автоматически.

Панель никогда не создаёт ключи при просмотре страницы или запуске worker. Для потерянного состояния восстановите резервную копию. Явная инициализация разрешена только при отсутствии файла и создаёт новую идентичность; существующий или повреждённый файл не перезаписывается.

## Конфигурация

Динамические определения хранятся в `/var/lib/quic-lab/interfaces/catalog.json`, состояние и ключи — в `<id>.json` (0600), наблюдения worker — в `<id>.status.json`. Формат состояния имеет `version: 1`; неизвестная версия отклоняется. Неверсионированное состояние экспериментальных сборок не обновляется автоматически.

Статический `vpn_interfaces` в admin.json тоже поддерживается. Сохранённая панелью запись с тем же ID имеет приоритет. Пример двух интерфейсов с одинаковой клиентской подсетью:

```json
"vpn_interfaces": [
  {"id":"plain","protocol":"wg","namespace":"ql-plain","interface":"wg0","transport":"169.254.231.0/30","endpoint":"vpn.example:51820","listen_port":51820,"address":"10.8.0.1/24","dns":"1.1.1.1","allowed_ips":["0.0.0.0/0"],"client_allowed_ips":["0.0.0.0/0"],"client_prefix":32,"keepalive":25,"mtu":1280},
  {"id":"obfuscated","protocol":"awg","namespace":"ql-obfuscated","interface":"wg0","transport":"169.254.232.0/30","endpoint":"vpn.example:51821","listen_port":51820,"address":"10.8.0.1/24","dns":"1.1.1.1","allowed_ips":["0.0.0.0/0"],"client_allowed_ips":["0.0.0.0/0"],"client_prefix":32,"keepalive":25,"mtu":1280}
]
```

ID, namespace, transport и публичные UDP-порты должны различаться. Внутренние адреса, имена туннелей и listen_port могут совпадать. Endpoint должен указывать на этот сервер. Внешний UDP-порт проверяется перед применением, но также сверяйте внешние firewall/NAT и другие сервисы. Служебная подсеть должна быть свободной на хосте.

## Импорт wg-easy / spcfox

Поддерживается старый JSON с объектами `server` и `clients`: ключи сервера и клиентов, PSK, имена, адреса, enabled, временные отметки, AWG1 параметры Jc/Jmin/Jmax/S1/S2/H1–H4. Отключённые peers сохраняются. При отсутствии приватного ключа клиента peer можно сохранить, но экспорт его полного файла недоступен. Неизвестные поля, неоднозначные/повторяющиеся JSON-ключи и неподдерживаемые параметры отвергаются.

Сам JSON не содержит endpoint, публичного проброса порта, полного DNS/MTU/routes/keepalive. Нужно явно указать их, внутренний listen_port, маску клиентов и transport. Совместимость схем сверена с [wg-easy v14](https://github.com/wg-easy/wg-easy/blob/v14/src/lib/WireGuard.js) и [spcfox](https://github.com/spcfox/amnezia-wg-easy/blob/master/src/lib/WireGuard.js); конкретный образ может отличаться. WG export в старом wg-easy использует /24, spcfox может выдавать адрес без маски: ориентируйтесь на существующий клиентский файл, а не угадывайте по имени контейнера.

Preview показывает сводку без секретов и не меняет хранилище. В панели она доступна 10 минут, связана с сессией и хешем данных/настроек. Применение не заменяет существующее состояние и не запускает сервис. CLI предоставляет тот же импорт:

```sh
./quic-lab-vpn-import --source /secure/wg0.json --config /secure/instance.json
./quic-lab-vpn-import --source /secure/wg0.json --config /secure/instance.json \
  --data-dir /var/lib/quic-lab/interfaces --apply --expect-digest REVIEWED_DIGEST
```

`instance.json` содержит один объект Config из примера, не обёртку `vpn_interfaces`. CLI создаёт только state: объявите тот же Config в admin.json или каталоге перед установкой. CLI проверяет владельца существующего каталога (или ближайшего существующего родителя) до записи и отказывается создавать ключи от другого UID. Выполняйте импорт от владельца хранилища. Для DynamicUser удобнее импорт из панели; обычный `sudo -u quic-lab` может не иметь доступа к StateDirectory за `/var/lib/private`. Исходный JSON и backup содержат приватные ключи — храните их с закрытыми правами.

Для CLI с DynamicUser запускайте отдельный systemd unit с теми же StateDirectory и передавайте исходники через credentials. После размещения бинарника из архива в `/opt/quic-lab/quic-lab-vpn-import` (root:root, 0755), preview можно выполнить так:

```sh
systemd-run --wait --pipe --collect \
  --property=User=quic-lab --property=DynamicUser=yes \
  --property='StateDirectory=quic-lab quic-lab-control' \
  --property=LoadCredential=source.json:/secure/wg0.json \
  --property=LoadCredential=instance.json:/secure/instance.json \
  /bin/sh -c 'exec /opt/quic-lab/quic-lab-vpn-import \
    --source "$CREDENTIALS_DIRECTORY/source.json" \
    --config "$CREDENTIALS_DIRECTORY/instance.json"'
```

Для применения добавьте к команде импортера `--data-dir /var/lib/quic-lab/interfaces --apply --expect-digest REVIEWED_DIGEST`. Не меняйте UID владельца общего StateDirectory вручную.

## Изоляция, восстановление и обновление

Каждый namespace имеет собственные интерфейсы, маршруты, firewall и conntrack. До выхода на хост клиентский адрес SNAT-ится в уникальный адрес служебной /30. Host DNAT доставляет публичный UDP-порт в соответствующий namespace; MASQUERADE обеспечивает выход. Маршрут клиентской подсети на хост не добавляется. IPv4 forwarding включается; чужие firewall-цепочки не сбрасываются. Разрешение исходящего forwarding добавляется после существующих правил хоста, чтобы сохранить их запреты, включая защиту клиентов legacy AWG. Это изоляция адресных пространств; доступ клиентов к адресам хоста определяется маршрутами и firewall, а не отдельной моделью tenant ACL.

Сетевой helper пишет журнал намерения до изменения ресурсов в `/run/quic-lab-vpn`. После оборванного запуска/очистки повторная операция завершает очистку. Не удаляйте журнал вручную при оставшихся ресурсах. Установщик сохраняет предыдущие units/config в `/var/lib/quic-lab-installer/<id>/transaction.json`, проверяет конфигурацию, запускает сервис и ждёт свежий статус с PID из systemd. Ошибка вызывает откат; незавершённый откат возобновляется следующим применением.

Бинарник и helper каждой версии хранятся неизменно в `/opt/quic-lab/interfaces/<id>/<digest>/`. Обновление одного экземпляра не заменяет исполняемые файлы соседнего. Старые версии сохраняются для отката; автоматическая сборка мусора не выполняется.

Низкоуровневая установка объявленного экземпляра:

```sh
python3 install-vpn-interface.py --instance plain --transport 169.254.231.0/30
systemctl status quic-lab-vpn-worker-plain quic-lab-vpn-network-plain
journalctl -u quic-lab-vpn-worker-plain -u quic-lab-vpn-network-plain
systemctl stop quic-lab-vpn-worker-plain quic-lab-vpn-network-plain
```

config/full backup включает динамический каталог, ключи и конфигурацию worker. Статусы и locks исключаются. Изменение каталога во время снимка приводит к отказу от несогласованной копии. Для restore остановите broker, все workers и network units; общая installation-блокировка запрещает restore при работающем worker. После restore установите broker из соответствующего архива и примените интерфейсы, чтобы восстановить units и сеть. Не удаляйте state для переустановки.

## Границы поддержки

- IPv4 ingress и forwarding; один IPv4 DNS; клиентские маршруты IPv6 сохраняются при импорте, но сервер не обеспечивает IPv6 forwarding.
- AWG1; более новые поля AWG не преобразуются в AWG1 автоматически.
- IPv4 pool /16../29, MTU 1280..1420, до 32 интерфейсов, до 4096 peers на интерфейс; это пределы валидации, не гарантия производительности.
- Road-warrior peers с одним /32 на сервере; site-to-site подсети за peer не поддержаны.
- Панель позволяет остановить интерфейс и отключить peer, но не удаляет их ключи автоматически.

## Повторяемые проверки

```sh
python3 scripts/test-vpn-network.py
python3 scripts/test-vpn-lifecycle.py
python3 scripts/test-vpn-control.py
go test ./internal/vpninterface ./internal/admin ./internal/awgserver ./cmd/server
go vet ./internal/vpninterface ./internal/admin ./cmd/vpn-interface ./cmd/vpn-import ./cmd/server
```

Linux live-тесты запускайте только в отдельном network+mount namespace с приватными `/run/netns` и `/run/quic-lab-vpn`. `QUIC_LAB_VPN_NET_TEST=1`, `QUIC_LAB_VPN_HELPER` — helper, `QUIC_LAB_VPN_WORKER` — worker. Опциональный `QUIC_LAB_WG_TOOL` включает проверку обычного kernel WireGuard через опубликованный UDP DNAT. `QUIC_LAB_VPN_LOAD_TEST=1` включает 24 peers, параллельные TCP/UDP echo, отзыв доступа и перезапуск с исходными ключами; стандартное окно нагрузки 30 секунд (`QUIC_LAB_VPN_LOAD_DURATION`, 5s..2m). Это функциональный stability smoke test, не benchmark пропускной способности.

`scripts/test-vpn-systemd.py` предназначен исключительно для одноразовой Linux VM с systemd. Privileged Docker больше не запускается: контейнер не изолирует ядро и устройства хоста. Сценарий требует root, обнаруженную VM вне контейнера и заранее подготовленный файл `/etc/quic-lab-test-vm` с единственной строкой `quic-lab disposable acceptance VM` и переводом строки. Никогда не создавайте этот маркер на общем или рабочем сервере.

На чистой одноразовой VM установите systemd, Python 3, iproute2, iptables, procps, libnss-systemd; поместите распакованный релиз и тестовый скрипт в `/opt/quic-lab`, подготовьте маркер и запустите `python3 /opt/quic-lab/test-vpn-systemd.py`. После испытаний удалите VM. Защита от случайного запуска проверяется без изменения системы командой `python3 scripts/test-vpn-systemd-guard.py`.

[Протокол проверок](vpn-interfaces-verification.md) отдельно отмечает исторические контейнерные испытания и границы текущей проверки VM-сценария.
