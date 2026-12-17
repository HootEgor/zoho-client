# Configuration

The service is configured by one YAML file, passed with `-conf` (default `config.yml`).
`config.yml` in the repository root is the annotated template and the authoritative list of keys.

**One process serves one OpenCart shop.** A second shop runs a second process with its own copy of
this file, its own systemd unit and its own listen port — nothing in the code is multi-tenant. See
`zohoclient-config.yml` (shop 1) and `zohoclient-config-ua.yml` (shop 2, the UA site) for the production
files, whose `${PLACEHOLDER}` values the deploy workflows substitute.

## Sections

| Section | Purpose |
|---|---|
| `env` | Environment name used by the logger (`local`, `production`, …) |
| `dry_run` | Stops all writes to Zoho *and* to OpenCart while leaving the read side running — see below |
| `sql` | OpenCart MySQL connection; `enabled: false` runs the service without a database |
| `mongo` | Optional order-version archive — **one database per instance**, see below |
| `telegram` | Optional admin notification bot — **one bot token per instance**, see below |
| `site` | **Everything that differs between shops** — see below |
| `zoho` | Zoho OAuth credentials plus the picklist vocabulary written onto records |
| `prod_repo` | External product repository used to fill in missing product Zoho IDs; `site_code` scopes lookups per shop |
| `listen` | HTTP API bind address, port, base path and bearer key |
| `smartsender` | Optional SmartSender ↔ Zoho Functions chat sync |
| `notify` | Optional shop `api/notify` endpoint: status change + customer letter 2–5 — see below |
| `certificates` | Optional certificate sync: shop uploads → Zoho contact, manager's verdict → shop — see below |

Two instances must not share a `site.log_file` either — they open it `O_APPEND` and would interleave
their output and share one rotation schedule.

Two instances must not share a `mongo.database`. Order versions are keyed by `order_id`
alone (`internal/database/mongo/mongo.go`, the `orders` collection), and OpenCart order ids restart
from 1 per shop, so a shared database would append versions of unrelated orders to one document.
Sharing the Mongo *server* is fine; give each shop its own database name.

Two instances published on one domain must not share a `listen.base_path`. Every endpoint lives
under that one namespace (`zoho` by default), so two instances that keep the default both answer at
`/zoho/...` and a reverse proxy cannot tell them apart. Give the second shop its own — `zoho-ua`,
say — and route by path with no rewriting:

```nginx
location /zoho/    { proxy_pass http://127.0.0.1:9800; }
location /zoho-ua/ { proxy_pass http://127.0.0.1:9801; }
```

Changing it moves every URL that instance serves, the webhook URLs registered in Zoho included.
An unusable value fails at startup rather than on the first request.

Two instances must not share a `telegram.api_key`. Notifications (`sendMessage`) would work from
both, but the bot also long-polls `getUpdates` for the `/level` command, and Telegram allows only
one such connection per token — the instances would keep terminating each other's poll with
409 Conflict. Give each shop its own bot; `telegram.bot_name` then also tells their messages apart.

## `dry_run`

`dry_run: true` lets an instance run against a live shop without changing anything — in Zoho or in
OpenCart. Useful for a new site: you can watch order monitoring, product resolution and the inbound
webhooks work before letting either side write.

**Still runs:** order polling, validation, currency and status resolution, the product Zoho id
lookup through `prod_repo` (including writing the resolved id to `oc_product.zoho_id`), the money
arithmetic, and the built Sales Order payload — logged in full at debug level, with a summary line
at info. Inbound webhooks are still received, authenticated, decoded, validated and diffed against
the order OpenCart holds; the reverse totals are computed and logged.

**Suppressed:** Contact creation, Sales Order create/update, Payments create/update, the customer
sync goroutine, the B2B Deal a `/webhook/b2b` call would create, the `[B2B]` marking, and — the
important one — writing `zoho_id` back to `oc_order`. Nothing is marked synced, so switching
`dry_run` back off lets every queued order sync normally.

On the inbound side `/webhook/order` writes nothing: no status change, no item replacement, no
total rewrite, and no `zoho_modified_time`. That last one matters — storing it would suppress the
same webhook as an echo once `dry_run` is switched off. What the update *would* have done is logged
instead, as `DRY RUN: order update not applied` with the same diff and totals the applied path
logs. `/webhook/b2b` answers `200` with an empty `zoho_id`, which is the truthful answer: no Deal
exists.

Since no order ever gets a `zoho_id` in this mode, most inbound webhooks will match no order at
all. That is expected here, so it is logged as `DRY RUN: no order carries this zoho_id, nothing to
update` and answered `200` rather than the `404` a live instance returns. A database that cannot
answer at all still fails loudly.

It is deliberately not a deploy variable. Flip it in `/etc/conf/<instance>.yml` and restart the
service; a deploy resets it to `false`, which is the fail-safe direction. Startup logs a `DRY RUN`
warning so an instance left in this mode is obvious.

## The `site` section

Every key is optional. An omitted key falls back to the value the service used when these were Go
constants — the first shop's — so an older config file behaves exactly as it did before. The whole
section is resolved and validated once at startup by `config.SiteSettings()`
(`internal/config/site.go`); an invalid value stops the process there rather than surfacing on the
first order that syncs. The resolved settings are printed in the startup log
(`site settings resolved`), so a deployment can be checked against what the process actually
decided.

Defaults live in `config.DefaultSiteSettings()`, which is also what the tests build against.

| Key | Default | Meaning |
|---|---|---|
| `name` | `default` | Log tag identifying the shop (the `site=` field on every line) |
| `log_file` | `zohoclient.log` | Log file inside the `-log` directory; **must differ per instance** |
| `timezone` | `Europe/Warsaw` | OpenCart datetimes and the Zoho payment timestamp; must equal the shop's `config_timezone`, since `date_added`/`date_modified` written to `oc_order` and `oc_order_history` are its wall clock |
| `language_id` | `2` | `oc_product_description.language_id` to read product names from |
| `lookback_days` | `30` | How far back the order poller looks at `date_modified` |
| `batch_limit` | `10` | Max orders per poll of a single status |
| `poll_interval` | `120` | Order poll interval, seconds |
| `customer_poll_interval` | `300` | Customer sync interval, seconds |
| `nip_custom_field_id` | `"2"` | `oc_custom_field` id holding the buyer's tax number |
| `post_terminal_field` | `field29` | `oc_order_simple_fields` column with the parcel-locker code |
| `other_recipient.flag_field` | — | `oc_order_simple_fields` column of the «Отримувач — інша особа» switch; empty = off |
| `other_recipient.name_field` / `phone_field` | — | Columns with the recipient's name (required with the flag) / phone (optional). A column missing in the table is warned at startup and read as empty |
| `other_recipient.yes_values` | — | Switch values meaning "another person", e.g. `[Так, Yes]` |
| `other_recipient.note` | `Отримувач — інша особа` | Heads the Sales Order Description of such an order |
| `shipping_item_uid` | `cd3cc23c-…` | `oc_product.product_uid` carriage is billed as |
| `currencies` | `[PLN, EUR]` | Currencies an order may be placed in |
| `order_statuses.poll` | `[1,2,5,17,22,23]` | `order_status_id` values that trigger a sync |
| `order_statuses.new` | `1` | Fresh-order status; also the Zoho status fallback |
| `order_statuses.canceled` | `7` | |
| `b2b_group_ids` | `[6,16,18,19]` | Customer groups routed to Deals; `[]` means none |
| `customer_categories` | see template | `customer_group_id` → Zoho `customer_category` |
| `total_codes` | identity | logical total → `oc_order_total.code`; **merged**, list only what differs |
| `features.*` | `true`, except `cash_register` | Optional subsystems, below |
| `cash_register.prefix` | `cr_` | Table prefix of the ruleta service (its `mysql.cr_prefix`) |
| `cash_register.url` | none | ruleta API root; with it every order gets its register pinned (`POST /v1/orders/{id}/register`) before it goes to Zoho. Empty: only the payment module assigns registers (online orders) |
| `cash_register.token` | none | ruleta token with the `sync` role (no secrets) |
| `payments.source` | `wfsync` | Where payment facts are read from, below |
| `shipping_code_map` | see template | shipping module code → logical post-type key |

### Feature flags

Each flag off makes its subsystem *inert*: the service never creates or reads the columns and
tables that subsystem owns, so a shop that lacks them runs cleanly.

| Flag | Off means |
|---|---|
| `features.payments` | `wf_payment_*` and `zoho_payment_*` columns are neither created nor selected; the payment pollers do not start; no Zoho Payments record is made. `zoho.payment_statuses` is then not required. |
| `features.customer_sync` | the customer poller does not start; `oc_customer.zoho_id` is not created. |
| `features.b2b` | no customer group counts as B2B, so no order is marked `[B2B]`; the `/zoho/webhook/b2b` route is not registered. |
| `features.cash_register` | (**off by default**) `posId` / `FOP` are not sent; `oc_order.register_id` and `zoho_pos_id` are neither created nor read. When on, the Tranzzo checkout id of the register ruleta stamped on the order (`register_id` → latest `cr_history.merchant`, else `cr_register.merchant`) goes out as `posId`, and the FOPs record with that `Tranzzo_checkout_id` as `FOP`. An order that reached Zoho before it had a register gets both on a later poll pass (`ProcessPosUpdates`), within `lookback_days`; `zoho_pos_id` records what was sent. |
| `smartsender.enabled` | the SmartSender poller and Zoho Functions client are not built. |

### Payment source

`features.payments` decides *whether* payments reach Zoho; `payments.source` decides *from where*
the payment facts are read. Everything downstream of the read is shared by both sources: the
logical status vocabulary in `entity/payment-status.go`, the `zoho.payment_statuses` picklist, and
the `zoho_payment_id` / `zoho_payment_status` columns this service owns on `oc_order`.

Both sources read the **same `wf_payment_*` columns** on `oc_order`. What the source selects is
the *vocabulary* those columns are written in, and hence how `wf_payment_status` is read:

| Source | Writer | `wf_payment_status` vocabulary | State |
|---|---|---|---|
| `wfsync` (default) | the wfsync service, driving Stripe | Stripe/Checkout strings — `requires_capture`, `succeeded`, `canceled`, … | implemented |
| `tranzzo` | the shop's own OpenCart module, driving Tranzzo | `init` → created, `auth` → held, `capture` → paid, `void` → canceled | inbound implemented; the `oc_tranzzo_queue` write-back is not |

The two vocabularies are disjoint and neither writer's values are valid to the other, so the
mapping is chosen by configuration rather than sniffed from the value. Getting it wrong is silent
and looks like a payment failure: an unknown string falls through to `entity.PaymentKeyError` and
is written to Zoho as the `error` picklist value, so a Tranzzo `auth` read with the Stripe map
would show a held payment as *Помилка операції*. `TestSiteSettings_PaymentStatusVocabularyFollowsSource`
pins both directions.

Because the columns are shared, the database layer still guards on `features.payments`: the columns
are created defensively, selected in `orderColumns()` and scanned in `scanOrderFromRows` for either
source, and `ProcessPendingPayments` / `ProcessPaymentUpdates` are source-agnostic.

#### The tranzzo exchange

`tranzzo` is the only bi-directional source. Besides reading `wf_payment_*`, it writes back to the
shop through `oc_tranzzo_queue`, whose cron worker the module runs once a minute:

| When | What goes out |
|---|---|
| an order webhook is applied | `{"status": "…", "sum": …, "zoho_id": "…"}` — a cancellation adds `"cancel": true` |
| a payments webhook lists a record this service did not create | `{"zoho_managed": true, "zoho_id": "…"}`, preceded by a `wf_payment_*` write |

Three things about it are easy to get wrong and are pinned by tests:

- **`payload.sum` is in major units.** Every other amount in this service is cents, including the
  `wf_payment_amount` read in the other direction.
- **The status string is matched as text against the module's own admin setting**, not against
  `zoho.order_status_map`. Nothing links the two but agreement on a phrase, and the live UA
  picklist does not match the module's shipped defaults.
- **Only write `wf_payment_*` after a takeover.** Until then the module owns those columns; after
  it, the module stops writing and reads them instead — on the queue task alone, with no polling
  in between, which is why the write must precede the task.

An omitted `payments.source` means `wfsync`, so a config file written before this key existed keeps
its exact behaviour. The resolved value appears in the startup `site settings resolved` line as
`payment_source=…`, in `GET /zoho/status` as `features.payment_source`, and on the bot's `/status`
as `payments (<source>)`.

### Post types

Two hops, because both ends vary per shop while the rules in between do not:

```
shipping_method name  ──(keyword rules, pl/ua/en, in code)──┐
                                                            ├──▶ logical key ──▶ zoho.post_types ──▶ Post_type
site.shipping_code_map[shipping_code]  ─(fallback only)─────┘
```

The method **name** is matched first; `shipping_code` is only consulted when the name says nothing
recognisable, because production data holds rows where the code and the name disagree. The five
logical keys are `inpost`, `inpost_courier`, `inpost_terminal`, `dhl_courier`, `pickup`, and
`zoho.post_types` must define all of them.

## The `zoho` section

Beyond the OAuth credentials, this section carries the picklist values written onto Zoho records.
**Field API names are not configurable** — every shop syncs into the same Zoho org, so they stay
fixed in `entity/zoho-order.go`.

| Key | Default | Meaning |
|---|---|---|
| `location` | `Польша` | `Location_DR` |
| `order_source` | `OpenCart` | `Order_Source` |
| `terms` | `Standard terms apply.` | `Terms_and_Conditions` |
| `chunk_size` | `200` | Max subform rows per Sales Order API call |
| `b2b_pipeline` | `B2B` | Deals pipeline name |
| `order_status_map` | see template | `order_status_id` → Zoho `Status` name, **and its reverse** for inbound webhooks |
| `order_status_b2b_map` | see template | the same for the Deals pipeline |
| `order_status_aliases` | none | extra Zoho `Status` name → `order_status_id`, **inbound only** |
| `post_types` | see template | logical post-type key → `Post_type` picklist |
| `payment_statuses` | see template | logical payment state → Payments status picklist |
| `payment_forms` | none | `oc_order.payment_code` → «Форма оплати» picklist; an unlisted code leaves the field empty (warned once the map is non-empty) |

`order_status_map` is used in **both** directions, and they are not symmetric:

- **Outbound**, a Sales Order the sync creates or overwrites always carries the name mapped for
  `order_statuses.new`, whatever the OpenCart status is. Zoho owns the record's status from there,
  so deriving it from OpenCart would let a re-push overwrite a status a Zoho user had moved on.
- **Inbound**, a status arriving on a Zoho webhook is resolved back to an OpenCart id through the
  whole map, so every status a Zoho user can set needs an entry here.

Because of that, do not trim the map to just the new-order status: that would leave inbound
webhooks unable to resolve any other status, and they would be logged as
`unknown status name from Zoho, keeping current`.

The map holds one name per id, so a Zoho status with no OpenCart status of its own (PL: *Отримано*,
*Очікує відправки*) goes into `order_status_aliases`, pointing at the id it should land on. An
alias is consulted only when the map has no such name, never outbound, and must not repeat a name
the map already has — startup rejects that.

The Stripe/wfsync status strings that feed `payment_statuses` are a contract with wfsync, not a
per-site setting, and live in `entity/payment-status.go`.

## `notify`

Inbound status changes that carry a customer letter are not written to MySQL: they go to the shop's
`POST index.php?route=api/notify` (com-opencart PR #107), which changes the status with
`addOrderHistory` (no stock OpenCart mail) and sends the letter in one request. Everything else is
still a direct write.

| Key | Default | Meaning |
|---|---|---|
| `enabled` | `false` | Off: every status is a direct write and no letter goes out |
| `url` | — | Full endpoint URL |
| `since` | empty | `YYYY-MM-DD` in the site timezone; orders placed earlier get no letter |
| `accepted_status` | `5` | Entering it sends letter 2 |
| `max_attempts` | `30` | Retries before a call is given up |
| `timeout` | `30` | Seconds per call |

The bearer key is `notify.key`; the production file has the placeholder `${NOTIFY_API_KEY}`, which
deploy fills from the GitHub secret of that name. The environment variable `NOTIFY_API_KEY`
overrides the file's value.

Triggers (matrix T9360ed54):

| Zoho → OpenCart | Letter | Note |
|---|---|---|
| → `accepted_status` (5) | `accepted` | also when the order is already in 5 — 1C moves it there itself; the shop sends it once per order |
| → canceled (7) with `DeclineReason` | `rejected` + `rejection_reason` | «інше» has no text field in Zoho: direct write, error logged |
| → canceled without a reason | — | direct write |
| → «Доукомплектація» (28) | — | direct write until Zoho carries the offer type and term (letter 4) |

The calls are queued in Mongo (`notify_queue`, keyed by the idempotency key
`zoho-<zoho_id>-<mail_code>-<Modified_Time>`), so `mongo.enabled` is required. One worker sends
them; a network error, 5xx, 401/403/404 and `409 in_progress` are retried with backoff (1 min doubling
to 30 min); `409 idempotency_key_reused`, `422` and other 4xx are given up at once. The status
never waits on the shop: after 3 failed attempts, on a `duplicate` and on a give-up it is written
directly if the order is still where it was. A webhook arriving while a letter waits records its
status on the pending job (`latest_status`), and that status is put back once the letter is done,
so a late letter cannot leave the order on an older status. Dry-run neither queues nor sends.

### `notify.expired_unpaid` — letter 5 timer (Ta8e7a818)

| Key | Default | Meaning |
|---|---|---|
| `mode` | `off` | `off`, `dry-run` (log each candidate once per process, queue nothing), `on` (needs `notify.enabled`) |
| `payment_codes` | — | `oc_order.payment_code` of a bank transfer (`filterit.0` on .com) |
| `days` | `7` | Age of `oc_order.proforma_mail_sent_at` (written by the shop with the proforma letter) |
| `awaiting_statuses` | — | The order counts as unpaid only while in one of these; must not hold the canceled status |
| `paid_statuses` | — | An order that has ever been in one of these (`oc_order_history`) is paid, whatever its status now; must not overlap `awaiting_statuses`. Empty: history not read |
| `interval` | `3600` | Seconds between ticks |

"Paid" is the order status: a manager records the transfer by moving the Sales Order on
(«Оплачено, формування ТТН» → 17), which takes it out of `awaiting_statuses`. An order can come
back to an awaiting status after that (17 → 5 on orders 18461 and 18524), so a `paid_statuses`
entry anywhere in its history also counts, as does a held or paid `wf_payment_status`. The age is computed by MySQL (`TIMESTAMPDIFF` against its own
`NOW()`), the clock the shop wrote the column with.

A candidate is queued as `expired_unpaid` with `order_status_id` = `site.order_statuses.canceled`
under the fixed key `timer-<order_id>-expired_unpaid`, so it is queued once per order whatever
became of the job; the shop also sends this letter once per order. Before every attempt the
worker re-reads the status and the history and drops the job if the order left the awaiting
statuses, has a paid status in its history, or the history cannot be read. Unlike the
other letters the cancellation is never written directly when the shop fails: no letter, no
cancellation. The service refuses to start on an invalid section, and the timer stays off when
`proforma_mail_sent_at` is missing from `oc_order`.

## `certificates`

Professional certificates customers (and guests) upload on the shop (`oc_customer_certificate`)
go to their Zoho contact; a manager's verdict set in Zoho comes back to the shop (T11a08660).
Whether a certificate is needed at all is still the shop's decision; nothing here blocks an order.

| Key | Default | Meaning |
|---|---|---|
| `enabled` | `false` | Off: no poller, no webhook route, no tables |
| `files_dir` | — | The shop's `DIR_UPLOAD` + `certificates`; a file is `<files_dir>/<customer_id>/<token>` |
| `site_url` | — | `https://<shop>/index.php?route=api/notify/certificate`; the key is `notify.key` |
| `poll_interval` | `120` | Seconds |
| `batch_limit` | `50` | Rows per pass |
| `fields.status` | — | **Required.** API name of the contact's status picklist (`CertificateStatus`) |
| `fields.reason` | empty | API name of the reason, textarea; cut to 2000 characters (`DeclineReason`) |
| `fields.date` | empty | API name of the upload date, DateTime; sent as RFC 3339 in `site.timezone` (`UploadDate`) |
| `fields.certificate_id` | empty | API name of the shop's certificate id, integer (`CertificateID`) |
| `fields.site_customer_id` | empty | API name of the shop's customer id, integer; not written for a guest (`SiteClientID`) |
| `statuses.pending` / `approved` / `rejected` | `Очікує перевірки` / `Підтверджений` / `Відхилений / Потрібне уточнення` | Picklist values for shop status 0 / 1 / 2 |

The names in brackets are the fields created in the shared Zoho org (T87c29085). `site.timezone`
matters for the date: OpenCart sets MySQL's session time_zone to its own, so `date_added` holds
the shop's wall clock.

An empty field name is not written. Needs `sql`, `zoho` and `mongo` (the status queue).

**Shop → Zoho.** Every pass reads rows never synced or whose `date_modified` moved since. The
contact is the one the row already went to, else `oc_customer.zoho_id` (only with
`site.features.customer_sync`), else an upsert by email/phone — the account's data for a customer,
the form's for a guest — which matches an existing contact rather than creating one. Files are
attached under their original name; each attached `(certificate_id, file)` is remembered, so a
repeat never attaches it twice. The fields belong to the newest certificate of the customer (of the
phone, for a guest); they are written only when status or reason differ from what the contact
holds as far as this service knows. A row that cannot succeed (no email or phone, file missing on
disk, Zoho `INVALID_DATA`) is logged at error level and skipped until it changes on the shop;
anything else is retried on the next pass.

State lives in two tables this service creates at startup (`CREATE TABLE IF NOT EXISTS`,
`internal/database/sql/sql-certificates.go`): `<prefix>zoho_certificate` (contact, last synced
`date_modified`, the contact's status/reason, last error) and `<prefix>zoho_certificate_file`.
`oc_customer_certificate` itself is only read. To resend a certificate, delete its
`zoho_certificate` row; to re-attach its files, its `zoho_certificate_file` rows.

**Zoho → shop.** `POST <base>/webhook/certificate` (see `docs/apiv1.md`). Dry-run stops both
directions.

## `prod_repo.site_code`

The repository holds one Zoho product id per site:

```
GET /bot/product/{uid}?site={site_code}
```

`site_code` is optional — left empty the parameter is omitted and the repository answers with the
default site's ids. A shop querying without it gets another shop's product ids, and Zoho then
rejects the Sales Order with `FILTER_CRITERIA_NOT_SATISFIED` on
`Ordered_Items[].Product_Name.id`. It is an opaque code, not a number, so quote it (e.g. `"00005"`).

Note that this only affects products the service *looks up*. A product whose `oc_product.zoho_id`
is already populated is never re-fetched — see `processProductsWithoutZohoID`. On a database seeded
from another shop those ids are the other shop's, and clearing them
(`UPDATE oc_product SET zoho_id = ''`) is what makes them be fetched again.

## Validation

`SiteSettings()` rejects, at startup:

- an unloadable `timezone`
- a non-positive `language_id`, `lookback_days`, `batch_limit`, `poll_interval`,
  `customer_poll_interval` or `chunk_size`
- an empty `shipping_item_uid`, `currencies` or `order_statuses.poll`
- an unknown key in `total_codes`
- a `shipping_code_map` value that is not a key of `zoho.post_types`
- a `zoho.post_types` missing any of the five logical keys
- a `zoho.order_status_map` with no entry for `order_statuses.new`
- a `zoho.payment_statuses` missing any logical payment state, when `features.payments` is on
- a `payments.source` that is neither `wfsync` nor `tranzzo`, when `features.payments` is on

## `prod_repo.fill_interval`, `prod_repo.fill_rate`

`oc_product.zoho_id` used to be filled only when a product went to Zoho in a site order, so a
product a manager added to a Sales Order in Zoho, never ordered on the site, made the order webhook
fail. Now every product with a non-empty `product_uid` and an empty `zoho_id` is looked up in the
repository at startup and every `fill_interval` (default `6h`, `0` disables), at most `fill_rate`
requests a second (default `5`). Each pass logs `product zoho_id fill done` with `candidates`,
`checked`, `filled`, `not_found`, `failed`.

When an order webhook still names a Zoho id no product carries, the update rolls back, a fill runs
for up to 20 s (products named like the Sales Order's lines first, recent misses skipped) and the
update is retried once. A product still missing fails the update with its Zoho id and its name from
the Sales Order.

