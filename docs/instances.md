<div dir="rtl">

# چند نئوتانل روی یک سرور (حالت instance)

نئوتانل می‌تواند روی یک سرور بیش از یک بار نصب شود: نسخه‌ی **پیش‌فرض** (همان `neotunnel` همیشگی) و یک یا چند نسخه‌ی **نام‌دار** (مثلاً `neofast`). هر نسخه‌ی نام‌دار برنامه، سرویس، تنظیمات، اینترفیس‌ها، جدول‌های nftables، قانون‌های مسیریابی (ip rule)، markها و پورت‌های خودش را دارد و هیچ‌وقت به تانل‌ها، قانون‌ها و پورت‌های نسخه‌ی دیگر دست نمی‌زند: ری‌استارت، به‌روزرسانی، `doctor --fix` و حذف یکی، دیگری را عوض نمی‌کند.

بدون `--instance` همه‌چیز دقیقاً مثل قبل است: همان نام‌ها، همان مسیرها، همان اولویت‌ها و همان فایل سرویس.

## نصب

</div>

```bash
# نسخه‌ی نام‌دار neofast کنار نئوتانل پیش‌فرض
curl -fsSL https://raw.githubusercontent.com/neoauroraproject/neotunnel/main/install.sh | sudo bash -s -- --instance neofast
# با پورت پنل دلخواه و پیشوند اینترفیس دیگر
... | sudo bash -s -- --instance neofast --panel-port 2097 --ifprefix na-
# نصب آفلاین
f=/root/neotunnel-linux-amd64; chmod +x "$f" && "$f" setup --instance neofast
```

<div dir="rtl">

پیش از هر تغییری، نصاب **preflight** می‌کند (همان «قانون صفر» NeoFast): اگر یکی از اینترفیس‌ها، جدول‌های nftables، اولویت‌های ip rule، پورت‌ها یا رنج آدرس‌هایی که این نسخه لازم دارد را چیز دیگری گرفته باشد (نسخه‌ی پیش‌فرض، نسخه‌ی نام‌دار دیگر، agent خود NeoFast یا هر برنامه‌ای)، با پیام روشن متوقف می‌شود و چیزی عوض نمی‌شود. بعد از نصب هم **postflight** می‌کند: اگر سرویس یا پورتی که قبلاً بالا بود از کار افتاده باشد، نسخه‌ی تازه را برمی‌دارد.

همین بررسی را بدون نصب هم می‌شود دید:

</div>

```bash
neotunnel-neofast instance preflight --panel-port 2097
neotunnel-neofast instance          # همه‌ی نام‌های این نسخه
neotunnel-neofast instance show --json
```

<div dir="rtl">

## استفاده

برنامه‌ی نسخه‌ی نام‌دار `/usr/local/bin/neotunnel-NAME` است و خودش می‌داند کدام نسخه است؛ این سه یکی‌اند:

</div>

```bash
sudo neotunnel-neofast status
sudo neotunnel --instance neofast status
sudo NEOTUNNEL_INSTANCE=neofast neotunnel status   # --instance بر متغیر محیطی مقدم است
```

<div dir="rtl">

پنل، API و توکن‌های هر نسخه جدا هستند: هر نسخه پنل خودش را روی پورت خودش دارد و توکن یک نسخه در پنل نسخه‌ی دیگر کار نمی‌کند. API همان است ([api.md](api.md))؛ پاسخ `GET /api/overview` حالا بخش `instance` را هم دارد (نام، سرویس، پیشوند اینترفیس، پیشوند جدول‌ها و رنج پورت).

## سرورهای خارج

سرور خارجی که به سرور اصلیِ یک نسخه‌ی نام‌دار وصل می‌شود، همان نسخه را نصب می‌کند (کنار هر نئوتانل پیش‌فرضی که آنجا هست). دستوری که `peer add` یا `peer connect` نشان می‌دهد خودش `--instance` را دارد:

</div>

```bash
curl -fsSL .../install.sh | sudo bash -s -- --instance neofast --no-panel --no-menu && sudo neotunnel-neofast apply '<کلید>'
```

<div dir="rtl">

کلید راه‌اندازی نام نسخه را در خود دارد؛ اگر با برنامه‌ی نسخه‌ی دیگری اجرا شود، رد می‌شود و دستور درست را می‌گوید.

## حذف

</div>

```bash
curl -fsSL .../uninstall.sh | sudo bash -s -- --instance neofast   # فقط neofast
sudo neotunnel-neofast uninstall                                    # همان
```

<div dir="rtl">

حذف نسخه‌ی پیش‌فرض (`uninstall.sh` بدون `--instance`) هم به نسخه‌های نام‌دار دست نمی‌زند.

## نام‌ها

| | پیش‌فرض | neofast |
|---|---|---|
| برنامه | `/usr/local/bin/neotunnel` | `/usr/local/bin/neotunnel-neofast` |
| تنظیمات | `/etc/neotunnel` | `/etc/neotunnel-neofast` (هویت در `instance.json`) |
| سرویس و لاگ | `neotunnel.service` | `neotunnel-neofast.service` (`journalctl -u neotunnel-neofast`) |
| اینترفیس‌ها | `nt-*`، تست: `ntx-*` | `nf-*`، تست: `nfx-*` (با `--ifprefix` قابل تغییر) |
| جدول‌های nftables | `neotunnel`، `neotunnel_*` | `neotunnel_neofast`، `neotunnel_neofast_*` |
| اولویت‌های ip rule | 7695، 7698، 7699، 7700 | 7795، 7798، 7799، 7800 |
| mark و شماره‌ی جدول مسیریابی | `0x4e54`–`0x4e57xxxx` | `0x4e60`–`0x4e63xxxx` |
| پورت‌های ثابت | 7710، 7711، 7712، 7713، 40417–40422 | 7810، 7811، 7812، 7813، 40517–40522 |
| پورت‌های تصادفی (پنل، ارتباط سرورها، relay) | 20000–60000 | 61000–65000 |
| پورت تانل‌ها از | WireGuard 51820، NeoObfs 30443، TCP 31443 | 61820، 62443، 63443 |
| رنج آدرس داخلی | `10.77.0.0/16` | `10.81.0.0/16` |

اولویت‌های 7400–7499 و markهای `0x4E46xxxx` مال agent خود NeoFast است و هیچ نسخه‌ای از نئوتانل از آن‌ها استفاده نمی‌کند. پیشوند اینترفیس ۲ یا ۳ حرف است که به `-` ختم می‌شود (مثل `nf-`)، تا نام تانل (تا ۱۰ حرف) و lane آن در ۱۵ حرف لینوکس جا شود، و نمی‌تواند با `nt-`/`ntx-` یا اینترفیس‌های برنامه‌های دیگر (`eth`، `wg`، `br`، `veth`…) هم‌پوشانی داشته باشد.

## محدودیت‌ها

- NeoExit یکی برای کل سرور است و فقط نسخه‌ی پیش‌فرض آن را نصب یا حذف می‌کند.
- تنظیم شبکه (boost) را اگر نسخه‌ی پیش‌فرض انجام داده باشد، نسخه‌ی نام‌دار دوباره انجام نمی‌دهد.
- به‌روزرسانی از پنل و `update` نصاب را از گیت‌هاب می‌گیرند؛ تا وقتی نصاب منتشرشده `--instance` را نشناسد، نسخه‌ی نام‌دار را آفلاین (با `setup --instance NAME` یا `install.sh --binary`) به‌روز کنید.

</div>
