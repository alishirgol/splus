<div dir="rtl">

# splus

کتابخانه‌ی Go برای ساخت بات‌های سروش‌پلاس. این پکیج ابزارهای لازم برای دریافت آپدیت، مدیریت پیام‌ها، کار با دکمه‌ها و رسانه‌ها و فراخوانی Bot API را در اختیار شما می‌گذارد.

## شروع سریع

### نصب

پس از انتشار مخزن، مسیر ماژول را از صفحه‌ی GitHub خود بردارید و در دستور زیر جایگزین کنید:

```bash
go get https://github.com/alishirgol/splus
```

در فایل Go نیز همان مسیر را import کنید:

```go
import "https://github.com/alishirgol/splus"
```

نسخه‌ی Go مورد نیاز: **1.22 یا بالاتر**.

### اولین بات

```go
package main

import (
	"log"

	"https://github.com/alishirgol/splus"
)

func main() {
	bot := splus.New("BOT_TOKEN")

	bot.Cmd("start", func(c *splus.Ctx) error {
		_, err := c.Reply("سلام! بات آماده است.")
		return err
	})

	log.Fatal(bot.Start())
}
```

توکن بات را در کد عمومی قرار ندهید. بهتر است آن را از متغیر محیطی بخوانید.

## نمای کلی

- `Bot`: ساخت بات، اتصال به API و ثبت هندلرها.
- `Update` و `Message`: مدل‌های داده‌ی دریافتی.
- `Ctx`: ابزارهای ساده برای کار در هندلرهای مسیریاب.
- `MessageOptions`: تنظیمات پیام‌های ارسالی.
- `File`: منبع فایل برای ارسال.
- `InlineKeyboard` و `ReplyKeyboard`: ساخت انواع کیبورد.
- `Middleware`: افزودن پردازش‌های مشترک به هندلرها.

## ساخت بات و تنظیمات

### `New`

```go
bot := splus.New("BOT_TOKEN")
```

بات را با تنظیمات پیش‌فرض می‌سازد. در این حالت پاسخ خودکار به callback فعال و تعداد تلاش مجدد برابر ۲ است.

### `NewWithOptions`

```go
bot := splus.NewWithOptions("BOT_TOKEN", splus.Options{
	Timeout:         30 * time.Second,
	Retries:         3,
	AutoAnswer:      true,
	Workers:         8,
	QueueSize:       64,
	MinChatInterval: time.Second,
	GlobalRate:      25,
	ShutdownTimeout: 10 * time.Second,
	Logger:           log.Default(),
	Debug:            false,
})
```

فیلدهای `Options`:

| فیلد | توضیح |
|---|---|
| `BaseURL` | آدرس پایه‌ی API؛ پیش‌فرض `https://api.splus.ir` |
| `Timeout` | زمان انتظار درخواست؛ پیش‌فرض ۳۰ ثانیه |
| `Retries` | تعداد تلاش مجدد |
| `AutoAnswer` | پاسخ خودکار به callback بدون پاسخ هندلر |
| `HTTPClient` | کلاینت HTTP دلخواه |
| `Logger` | لاگر؛ اگر `nil` باشد لاگ عادی چاپ نمی‌شود |
| `Workers` | تعداد workerهای پردازش |
| `QueueSize` | اندازه‌ی صف هر worker |
| `MinChatInterval` | حداقل فاصله‌ی ارسال به یک چت |
| `GlobalRate` | محدودیت ارسال/ویرایش در ثانیه برای کل بات |
| `ShutdownTimeout` | زمان انتظار هنگام خاموش‌شدن |
| `Debug` | ثبت جزئیات درخواست‌ها |

## دریافت پیام و هندلرها

### هندلرهای ساده

```go
bot.OnMessage(func(m splus.Message) {
	log.Println("پیام:", m.Content())
})

bot.OnEditedMessage(func(m splus.Message) {
	log.Println("ویرایش:", m.Content())
})

bot.OnAnyMessage(func(m splus.Message) {
	log.Println("پیام جدید یا ویرایش‌شده:", m.Content())
})
```

- `OnMessage`: فقط پیام جدید.
- `OnEditedMessage`: فقط پیام ویرایش‌شده.
- `OnAnyMessage`: پیام جدید و ویرایش‌شده.
- `OnMessageFiltered`: فیلتر دلخواه.
- `OnCommand`: دستور مشخص.
- `OnCallback`: کلیک دکمه.
- `OnUpdate`: تمام آپدیت‌ها.

### فیلتر سفارشی پیام

```go
bot.OnMessageFiltered(splus.MessageFilter{
	New:    true,
	Edited: false,
}, func(m splus.Message) {
	log.Println(m.Text)
})
```

برای دریافت هر دو نوع، هر دو مقدار را `true` کنید.

### دستورها

```go
bot.OnCommand("start", func(m splus.Message) {
	_, _ = bot.SendText(context.Background(), m.Chat.ID, "سلام!")
})
```

نام دستور بدون `/` وارد می‌شود. دستورها به حروف بزرگ و کوچک حساس نیستند.

### هندلرهای Ctx و Router

```go
bot.Cmd("start", func(c *splus.Ctx) error {
	_, err := c.Reply("سلام " + c.Sender().FirstName)
	return err
})

bot.Text(func(c *splus.Ctx) error {
	_, err := c.Reply("متن شما: " + c.Text())
	return err
})

bot.Hears(`^سلام`, func(c *splus.Ctx) error {
	_, err := c.Reply("سلام!")
	return err
})

bot.Media(func(c *splus.Ctx) error {
	_, err := c.Reply("رسانه دریافت شد")
	return err
})

bot.Action("menu:", func(c *splus.Ctx) error {
	_ = c.Answer("انتخاب شد", false)
	_, err := c.Edit("گزینه: " + c.Data())
	return err
})

bot.Edited(func(c *splus.Ctx) error {
		log.Println("متن ویرایش‌شده:", c.Text())
	return nil
})
```

| متد | کاربرد |
|---|---|
| `Cmd(name, handler)` | اجرای هندلر برای دستور |
| `Text(handler)` | پیام دارای متن |
| `Hears(pattern, handler)` | تطبیق متن یا کپشن با regex |
| `Media(handler)` | پیام رسانه‌ای |
| `Action(prefix, handler)` | callback با پیشوند مشخص |
| `Edited(handler)` | پیام ویرایش‌شده |

برای callbackها اولین پیشوند مطابق اجرا می‌شود. برای پیام‌ها ابتدا دستور بررسی می‌شود و سپس مسیرهای متن، regex و رسانه. مسیرهای خاص‌تر را قبل از مسیرهای عمومی ثبت کنید.

## Middleware

میدلور قبل و بعد از هندلر می‌تواند کارهایی مانند لاگ یا بررسی دسترسی انجام دهد.

```go
bot.Use(splus.Logging())
bot.Use(splus.AllowUsers("123456", "789012"))
bot.Use(splus.OnlyPrivate())
```

- `Logging()`: ثبت اطلاعات اجرای هندلر.
- `AllowUsers(ids...)`: محدودکردن دسترسی به کاربران مشخص.
- `OnlyPrivate()`: اجازه‌ی ادامه فقط در چت خصوصی.
- `Use(mw...)`: ثبت میدلورها.
- `OnError(fn)`: دریافت خطاهای هندلر.

نمونه‌ی میدلور:

```go
bot.Use(func(next splus.HandlerFunc) splus.HandlerFunc {
	return func(c *splus.Ctx) error {
		if c.Text() == "" {
			return nil
		}
		return next(c)
	}
})
```

## اطلاعات داخل `Ctx`

در هندلرهای Router، شیء `*splus.Ctx` در دسترس است.

| متد | توضیح |
|---|---|
| `ChatID()` | شناسه‌ی چت |
| `UserID()` | شناسه‌ی فرستنده |
| `Sender()` | اطلاعات فرستنده |
| `Text()` | متن یا کپشن |
| `Data()` | داده‌ی callback |
| `Command()` | نام دستور |
| `Args()` | آرگومان‌های دستور به‌صورت slice |
| `ArgString()` | متن کامل پس از دستور |
| `Set(key, value)` | ذخیره‌ی داده‌ی موقت |
| `Get(key)` | دریافت داده‌ی موقت |
| `Send(text, opts...)` | ارسال پیام به چت جاری |
| `Reply(text, opts...)` | پاسخ به پیام جاری |
| `ReplyHTML(text, opts...)` | پاسخ با HTML |
| `SendFile(file, caption)` | ارسال فایل |
| `Edit(text, opts...)` | ویرایش پیام جاری |
| `EditKeyboard(markup)` | تغییر کیبورد پیام |
| `Delete()` | حذف پیام جاری |
| `Answer(text, alert)` | پاسخ به callback |
| `Typing()` | نمایش وضعیت تایپ |
| `Ask(prompt, timeout)` | پرسیدن سؤال و انتظار برای پاسخ |

## ارسال پیام

### ارسال ساده

```go
ctx := context.Background()

_, err := bot.SendText(ctx, chatID, "سلام")
if err != nil {
	log.Println(err)
}
```

`SendText` پیام را ارسال کرده و نتیجه را به‌صورت `*Message` برمی‌گرداند.

### HTML و Markdown

```go
_, err := bot.SendHTML(ctx, chatID,
	"<b>سلام</b>، به بات خوش آمدید",
)
```

```go
safe := splus.EscapeMarkdownV2(userText)
_, err := bot.SendMarkdown(ctx, chatID, "*پیام:* "+safe)
```

برای متن کاربر از `EscapeHTML` یا `EscapeMarkdownV2` استفاده کنید تا علامت‌های ویژه باعث خراب‌شدن قالب نشوند.

### گزینه‌های پیام

```go
_, err := bot.SendText(ctx, chatID, "پیام",
	splus.OptHTML(),
	splus.OptReplyTo(messageID),
	splus.OptNoPreview(),
)
```

توابع گزینه‌ساز:

| تابع | کاربرد |
|---|---|
| `OptHTML()` | قالب HTML |
| `OptMarkdown()` | قالب MarkdownV2 |
| `OptKeyboard(markup)` | افزودن کیبورد |
| `OptReplyTo(id)` | ریپلای به پیام |
| `OptNoPreview()` | غیرفعال‌کردن پیش‌نمایش لینک |

`MessageOptions` شامل `ParseMode`، `Entities`، `ReplyMarkup`، `DisableWebPagePreview`، `ReplyToMessageID` و `AllowSendingWithoutReply` است.

### ارسال متن طولانی

```go
parts, err := bot.SendLong(ctx, chatID, longText)
if err != nil {
	log.Println(err)
}
log.Println("تعداد پیام‌ها:", len(parts))
```

`SendLong` متن‌های طولانی را به چند پیام تقسیم می‌کند.

### پاسخ به پیام

```go
_, err := bot.ReplyText(ctx, message, "پاسخ شما")
```

یا در `Ctx`:

```go
_, err := c.Reply("پاسخ شما")
```

### فوروارد و کپی

```go
_, err := bot.ForwardMessage(ctx, targetChatID, sourceChatID, messageID)
```

```go
_, err = bot.CopyMessage(ctx, targetChatID, sourceChatID, messageID, "کپشن جدید")
```

## ارسال فایل و رسانه

### ساخت فایل

| سازنده | کاربرد |
|---|---|
| `FromPath(path)` | فایل از مسیر محلی |
| `FromURL(url)` | فایل از URL |
| `FromID(fileID)` | فایل موجود در سرور |
| `FromBytes(name, data)` | فایل از بایت‌ها |
| `FromReader(name, reader)` | فایل از `io.Reader` |

### ارسال سند

```go
_, err := bot.SendDocument(ctx, chatID,
	splus.FromPath("report.pdf"),
	"گزارش",
	nil,
)
```

### ارسال تصویر

```go
_, err := bot.SendPhoto(ctx, chatID,
	splus.FromPath("photo.jpg"),
	"تصویر",
	nil,
)
```

### ارسال ویدیو یا صوت

```go
_, err := bot.SendVideo(ctx, chatID,
	splus.FromPath("video.mp4"),
	"ویدیو",
	nil,
)
```

```go
_, err = bot.SendAudio(ctx, chatID,
	splus.FromPath("audio.mp3"),
	"صوت",
	nil,
)
```

### ارسال خودکار فایل

```go
_, err := bot.SendFile(ctx, chatID,
	splus.FromPath("file.zip"),
	"فایل پیوست",
	nil,
)
```

`SendFile` نوع ارسال را بر اساس پسوند فایل انتخاب می‌کند.

### سایر رسانه‌ها

```go
bot.SendAnimation(ctx, chatID, file, caption, extra)
bot.SendVoice(ctx, chatID, file, caption, extra)
bot.SendVideoNote(ctx, chatID, file, extra)
bot.SendSticker(ctx, chatID, file, extra)
```

همچنین:
- `SendMediaGroup(ctx, chatID, media)` برای آلبوم.
- `SendLocation(ctx, chatID, latitude, longitude, extra)` برای موقعیت.
- `SendContact(ctx, chatID, phone, firstName, extra)` برای مخاطب.
- `SendChatAction(ctx, chatID, action)` برای وضعیت‌هایی مانند تایپ.

## کیبوردها

### کیبورد شیشه‌ای

```go
kb := splus.InlineGrid(2,
	splus.Btn("گزینه اول", "menu:1"),
	splus.Btn("گزینه دوم", "menu:2"),
)

_, err := bot.SendKeyboard(ctx, chatID, "انتخاب کنید", kb)
```

### دکمه‌ی لینک

```go
kb := splus.InlineRow(
	splus.URLBtn("بازکردن سایت", "https://example.com"),
)
```

### کیبورد معمولی

```go
kb := splus.TextKeyboard(
	[]string{"شروع", "راهنما"},
	[]string{"تنظیمات"},
)

_, err := bot.SendKeyboard(ctx, chatID, "منو", kb)
```

### حذف کیبورد

```go
_, err := bot.SendText(ctx, chatID, "کیبورد حذف شد",
	splus.OptKeyboard(splus.HideKeyboard()),
)
```

### سازنده‌ها و ابزارهای کیبورد

| تابع | کاربرد |
|---|---|
| `Btn(text, data)` | دکمه‌ی callback |
| `URLBtn(text, link)` | دکمه‌ی لینک |
| `NewButton(text, callbackData, url)` | ساخت دکمه با بررسی طول callback |
| `NewInlineKeyboard(rows...)` | ساخت کیبورد شیشه‌ای |
| `InlineRow(buttons...)` | یک ردیف دکمه |
| `InlineGrid(cols, buttons...)` | چیدمان دکمه‌ها در ستون‌ها |
| `InlineKeyboard.AddRow(buttons...)` | افزودن ردیف |
| `ConfirmKeyboard(...)` | کیبورد تأیید/لغو |
| `PaginationRow(prefix, page, totalPages)` | ردیف صفحه‌بندی |
| `CallbackData(prefix, parts...)` | ساخت داده‌ی callback |
| `ParseCallbackData(data)` | تجزیه‌ی callback |
| `NewReplyKeyboard(...)` | ساخت کیبورد معمولی |
| `TextKeyboard(rows...)` | کیبورد متنی |
| `ContactRequestKeyboard(label)` | دکمه‌ی درخواست مخاطب |
| `LocationRequestKeyboard(label)` | دکمه‌ی درخواست موقعیت |
| `HideKeyboard()` | حذف کیبورد معمولی |

نمونه‌ی صفحه‌بندی:

```go
buttons := splus.PaginationRow("page:", 2, 5)
kb := splus.InlineRow(buttons...)
```

## callback و دکمه‌ها

```go
bot.Action("menu:", func(c *splus.Ctx) error {
	_ = c.Answer("انتخاب ثبت شد", false)
	_, err := c.Edit("داده: " + c.Data())
	return err
})
```

- `AnswerCallback(ctx, id, text, alert)`: پاسخ به کلیک.
- `AnswerCallbackQuery(ctx, id, options)`: نسخه‌ی قابل تنظیم با پارامترهای API.
- `Ctx.Answer(text, alert)`: پاسخ به callback جاری.
- `AutoAnswer`: پاسخ خودکار در صورت عدم پاسخ هندلر.

## ویرایش و حذف پیام

### ویرایش متن

```go
_, err := bot.EditText(ctx, chatID, messageID, "متن جدید")
```

### ویرایش کیبورد

```go
err := bot.EditKeyboard(ctx, chatID, messageID, newKeyboard)
```

برای حذف کیبورد، `nil` بدهید.

### حذف پیام

```go
_, err := bot.DeleteMessage(ctx, chatID, messageID)
```

```go
err = bot.DeleteMessages(ctx, chatID, 10, 11, 12)
```

متدهای سطح پایین‌تر:
- `EditMessageText`
- `EditMessageCaption`
- `EditMessageMedia`
- `EditMessageReplyMarkup`

## مکالمه‌ی چندمرحله‌ای

### انتظار برای پیام

```go
reply, err := bot.WaitForMessage(ctx, chatID, userID, time.Minute)
if err != nil {
	return err
}
log.Println(reply.Content())
```

پیام بعدی همان کاربر در همان چت دریافت می‌شود. دستورهایی که با `/` شروع می‌شوند برای هندلرهای معمول باقی می‌مانند. برای هر کاربر و چت فقط یک انتظار هم‌زمان مجاز است.

### پرسش مستقیم

```go
answer, err := bot.Ask(ctx, chatID, userID, "نام شما؟", time.Minute)
if err != nil {
	return err
}
_, err = bot.SendText(ctx, chatID, "سلام "+answer)
```

در `Ctx` نیز `c.Ask(prompt, timeout)` وجود دارد.

## دریافت و دانلود فایل

### اطلاعات فایل

```go
info, err := bot.GetFile(ctx, fileID)
if err != nil {
	return err
}
log.Println(string(info))
```

### دانلود به فایل

```go
err := bot.DownloadToFile(ctx, fileID, "download.bin")
```

### دانلود به حافظه

```go
data, err := bot.DownloadFile(ctx, fileID, "")
if err != nil {
	return err
}
log.Println("bytes:", len(data))
```

### دانلود به Writer

```go
var buf bytes.Buffer
size, err := bot.DownloadTo(ctx, fileID, &buf)
```

حداکثر حجم دانلود با `MaxDownloadSize` مشخص شده است.

## اجرای بات

### `Start`

```go
if err := bot.Start(); err != nil {
	log.Fatal(err)
}
```

Long Polling را با تنظیمات پیش‌فرض شروع می‌کند و به سیگنال‌های خاموش‌شدن گوش می‌دهد.

### `Run`

```go
ctx, cancel := context.WithCancel(context.Background())
defer cancel()

err := bot.Run(ctx, 30, false, nil)
```

پارامترها:
- `ctx`: لغو اجرا.
- `pollTimeout`: زمان انتظار Long Poll بر حسب ثانیه.
- `dropPending`: نادیده‌گرفتن آپدیت‌های قبلی.
- `allowed`: انواع آپدیت مجاز.

### توقف و وضعیت

```go
bot.Stop()

if bot.Running() {
	log.Println("bot is running")
}
```

- `Stop()`: توقف اجرا.
- `Running()`: بررسی وضعیت.

### پردازش آپدیت دستی

```go
var update splus.Update
if err := json.Unmarshal(data, &update); err != nil {
	return err
}
bot.ProcessUpdate(update)
```

## وبهوک

### اجرای وبهوک با تنظیمات

```go
err := bot.RunWebhookWithOptions(ctx, splus.WebhookOptions{
	PublicURL:   "https://example.com",
	Port:        8443,
	SetHook:     true,
	SecretToken: "SECRET",
	CertFile:    "cert.pem",
	KeyFile:     "key.pem",
})
```

فیلدهای `WebhookOptions`:

| فیلد | توضیح |
|---|---|
| `PublicURL` | آدرس عمومی سرور |
| `Port` | پورت؛ پیش‌فرض ۸۰۸۰ |
| `Host` | آدرس شنود؛ پیش‌فرض `0.0.0.0` |
| `Path` | مسیر دریافت آپدیت |
| `SetHook` | ثبت وبهوک هنگام شروع |
| `Extra` | پارامترهای اضافی |
| `SecretToken` | توکن تأیید درخواست |
| `CertFile` / `KeyFile` | فایل‌های TLS |

### متدهای وبهوک

```go
_, err := bot.SetWebhook(ctx, webhookURL, nil, nil)
```

- `SetWebhook(ctx, url, extra, certificate)`
- `DeleteWebhook(ctx, dropPending)`
- `GetWebhookInfo(ctx)`
- `RunWebhook(ctx, publicURL, port, host, path, setHook, extra)`
- `RunWebhookWithOptions(ctx, options)`

## اطلاعات بات و API

### اطلاعات بات

```go
me, err := bot.Me(ctx)
if err != nil {
	return err
}
log.Println(me.Username)
```

- `Me(ctx)`: اطلاعات بات به‌صورت `*User` و با cache.
- `GetMe(ctx)`: پاسخ خام API.
- `GetUpdates(ctx, offset, limit, timeout, allowed)`: دریافت دستی آپدیت‌ها.

### فراخوانی هر متد API

```go
result, err := bot.Call(ctx, "getChat", map[string]any{
	"chat_id": chatID,
})
```

برای decode مستقیم:

```go
var chat struct {
	ID    any    `json:"id"`
	Title string `json:"title"`
}
err := bot.CallInto(ctx, "getChat", map[string]any{
	"chat_id": chatID,
}, &chat)
```

`Call` و `CallInto` از مدیریت خطا و تلاش مجدد کتابخانه استفاده می‌کنند.

## مدیریت چت و دستورات بات

### دستورات منوی بات

```go
err := bot.SetCommands(ctx,
	splus.Command{Command: "start", Description: "شروع"},
	splus.Command{Command: "help", Description: "راهنما"},
)
```

متدها:
- `SetMyCommands(ctx, commands, extra)`
- `SetCommands(ctx, commands...)`
- `DeleteMyCommands(ctx, extra)`
- `GetMyCommands(ctx, extra)`

### عملیات چت

- `GetChat(ctx, chatID)`
- `PinChatMessage(ctx, chatID, messageID)`
- `UnpinChatMessage(ctx, chatID, messageID)`
- `GetUserProfilePhotos(ctx, userID, offset, limit)`
- `GetStickerSet(ctx, name)`

نمونه:

```go
_, err := bot.PinChatMessage(ctx, chatID, messageID)
```

## ارسال گروهی

```go
results := bot.Broadcast(ctx, []any{chat1, chat2, chat3}, "اطلاعیه")
for _, result := range results {
	if result.Err != nil {
		log.Println(result.ChatID, result.Err)
	}
}
```

`Broadcast` نتیجه‌ی هر چت را در `BroadcastResult` شامل `ChatID` و `Err` برمی‌گرداند.

## مدل‌های اصلی

### `Update`

شامل `UpdateID` و یکی از موارد `Message`، `EditedMessage` یا `CallbackQuery` است. فیلد `Raw` داده‌ی خام JSON را نگه می‌دارد.

### `Message`

فیلدهای اصلی:
- `MessageID`, `Date`
- `Text`, `Caption`
- `Chat`, `From`
- `ReplyTo`
- `Entities`, `CaptionEntities`
- `MediaGroupID`
- `Photo`, `Document`, `Audio`, `Video`, `Voice`, `Animation`, `VideoNote`, `Sticker`
- `Contact`, `Location`
- `Raw`

متدهای کمکی:

| متد | توضیح |
|---|---|
| `Content()` | متن یا کپشن |
| `Time()` | زمان پیام |
| `ChatID()` | شناسه‌ی چت |
| `UserID()` | شناسه‌ی کاربر |
| `IsCommand()` | آیا پیام دستور است |
| `Command()` | نام دستور |
| `Args()` | آرگومان‌ها |
| `MediaType()` | نوع رسانه |
| `FileID()` | شناسه‌ی فایل رسانه |

### `Chat`

فیلدهای `ID`، `Type`، `Title`، `Username`، `FirstName`.

- `IDString()`: شناسه به رشته.
- `IsPrivate()`: چت خصوصی.
- `IsGroup()`: گروه یا سوپرگروه.

### `User`

فیلدهای `ID`، `IsBot`، `FirstName`، `LastName`، `Username`، `LanguageCode`.

- `IDString()`: شناسه به رشته.
- `FullName()`: نام کامل.

### `CallbackQuery`

فیلدهای `ID`، `From`، `Message`، `Data`.
- `ChatID()`: شناسه‌ی چت پیام callback یا شناسه‌ی فرستنده.

### سایر مدل‌ها

- `FileInfo`: اطلاعات فایل، اندازه، نام، MIME، ابعاد و مدت.
- `Contact`: شماره و نام مخاطب.
- `Location`: طول و عرض جغرافیایی.
- `MessageEntity`: نوع، offset، length، URL و کاربر.
- `Command`: نام دستور و توضیح.
- `BroadcastResult`: شناسه‌ی مقصد و خطای ارسال.

## متدهای عمومی و کمکی

### ابزارهای شناسه و متن

```go
id, err := splus.ParseID("123456789")
if err != nil {
	log.Println(err)
}
```

- `ParseID(value)`: تبدیل رشته به شناسه‌ی عددی.
- `Ptr(value)`: ساخت اشاره‌گر به مقدار.
- `EncodeQuery(values)`: تبدیل `url.Values` به رشته‌ی query.
- `EscapeHTML(text)`: escape متن برای HTML.
- `EscapeMarkdownV2(text)`: escape متن برای MarkdownV2.

### خطاها

- `Error`: خطای API با `Message`، `Code`، `Response` و `RetryAfter`.
- `IsRateLimited(err)`: بررسی محدودیت نرخ.
- `IsForbidden(err)`: بررسی خطای دسترسی.
- `IsNotModified(err)`: بررسی پاسخ «تغییری نکرده».
- `ErrTimeout`: خطای پایان زمان انتظار.
- `WebhookPorts`: پورت‌های متداول وبهوک.
- `MaxMessageLength`: طول پیام تعریف‌شده در کتابخانه.
- `MaxDownloadSize`: حداکثر اندازه‌ی دانلود.

## نکات

- خطاهای متدهای ارسال و API را بررسی کنید.
- برای اجرای طولانی‌مدت، `Start()` یا `Run()` را استفاده کنید.
- برای بات‌های پرترافیک، تعداد `Workers` و `QueueSize` را متناسب با سرور تنظیم کنید.
- شناسه‌ها ممکن است عددی بزرگ باشند؛ برای نمایش از `IDString()` استفاده کنید.
- در ارسال رسانه، `extra` برای پارامترهای اضافه‌ی API است.
- در ارسال گروهی، نتیجه‌ی هر مقصد جداگانه بررسی شود.

</div>
