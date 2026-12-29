# Testing guide

Words used here: a **collection** is a folder of requests. An **environment** is a set of values such as addresses and keys,
used in requests as `{{name}}`. A **target** is one host or version of your application.

## Compare several hosts or versions

1. *Compare & tests* → *Targets* → **+ Target**. Enter a name, for example "QA v2.4", and the address. The address replaces the beginning of
   every request, either `{{baseUrl}}` or `https://host`. If this host needs its own credentials, choose the environment that contains them.
2. Mark production with **This is production**. ApiStorm then asks before every run and says how many requests it will send.
3. Open a request and press **Compare**. Choose the targets and one of them as the *baseline*. The others are compared with it.

The result shows one column per target. Click a cell to see each difference, both replies side by side and the request that was sent.
**Copy as bug report** gives you a text for your ticket system; credentials are hidden in it.

Some values always differ, such as ids and times. ApiStorm finds many of them by calling the baseline twice (by default only for GET requests,
so that no message is sent twice). For the others, click **Ignore** or **Type only** next to the difference. The rule is saved with the request.
Generated values such as `{{$uuid}}` are the same for all targets.

## Regression tests

*Compare & tests* → *Tests* → **+ Test**. Choose a collection, the targets and what to do with the replies:

- **Run the checks of the requests:** status, times, JSON fields and scripts, as saved in the requests.
- **Also compare all targets with the baseline:** for example the new version with the current one.
- **Also compare with the saved replies:** save good replies once in the menu of a finished test, *Save replies of … as expected*. Later runs must match them.

Requests can be used as *setup* (once before, for example a login) or *cleanup* (always at the end).
With *data rows* every request runs once per line of a CSV file. With an *API description* (OpenAPI), every reply is checked against it,
and the result shows which operations were not tested.

Run a test every night with *Schedules*, or in a pipeline with `apistorm test --suite NAME`.

## Negative tests

They answer the question: does the API refuse wrong requests? ApiStorm makes the wrong variants itself: missing fields, `null`, wrong types,
values just beyond the limits, values that are not in the list, broken JSON, no login, a wrong method.

Open the menu **⋯** of a request or a collection → **Negative tests…**, select what you need, and press **Run**.

- A request **passes** when the API refuses it with a 4xx status (401 or 403 for a missing or wrong login).
- It **fails** when the API accepts it, or answers with a 5xx error.
- The unchanged request is sent too. If that one fails, the address or the login is wrong, and the other results mean nothing.

With an OpenAPI description, ApiStorm knows the rules and only makes requests that really break them. Without one it has to guess what is required;
those are marked *guess*. Unselect what your API allows on purpose. **Save as collection and test** keeps the selection for later runs.

> If the API accepts a wrong request by mistake, it may really send a message. Use a test system.

## Delivery reports

**Over the API:** use `{{$callbackUrl}}` as the callback address in your request. The report that arrives there belongs to this request,
and its time is measured. If your platform reports to a fixed address instead, open the request → *Settings* → *Callbacks & delivery reports*
and choose *A value from the response*, for example `$.messageId`. Then enter in *Callbacks* → the bin → *Settings* → *Correlation field* where this id is in the report.
Your platform must be able to reach ApiStorm: see [Callback address](operations.md#callback-address).

**Over SMPP:** *SMPP* → **+ Connection** with the data of the gateway. *Sent* shows every message with its report,
*PDU trace* the packets with all fields.

**From end to end:** let your application send to the simulated message centre (*SMPP* → **+ Centre**) instead of the real one.
In a test, open *Delivery of the message* and choose the centre. The test then checks that the message arrived there, with the right number and text,
and that the report came back. **Quick setup** creates a complete example. In it, numbers ending in `000000` are refused,
`111111` are undeliverable, `222222` expire, and `333333` get no report.

If several versions of your application use the same centre, give each target its own *SMPP system id*, so that their messages are not mixed up.

## Load tests

*Load test* → choose a request, a collection or SMPP connections. Then:

- **Fixed rate** sends the same number of requests per second no matter how slow the answers are. Use it to check whether the application keeps up.
- **Virtual users** each wait for the answer before they send again. Use it with a number of iterations to send a campaign once.
- **Thresholds** such as `p95 < 300 ms` decide whether the run passed.
- Test data comes from a CSV or Excel file or directly from *Numbers*.

During the test you can pause it, change the speed and reset the statistics, for example after the warm-up.
Arrange the charts with **＋ Add chart**. p95 means: 95 % of the requests were faster than this.

## WebSocket, server-sent events, gRPC

Press **＋** next to the tabs. For gRPC, press **⟳ Reflect** if the server offers reflection, or add the `.proto` files under *Proto / schema*.
Files that a `.proto` file imports must be added too, except those of Google. Turn **TLS** off for a local server without encryption.
Connections end five minutes after you close the page.
