<script lang="ts">
  // "Войти через сайт" of the welcome screen: the site's page that adds the key to the app, or a
  // code sent by email (the sign-in the phone apps have). Both end with a key, which the app takes
  // like a pasted one.
  import Dialog from "./Dialog.svelte";
  import Icon from "./Icon.svelte";
  import Spinner from "./Spinner.svelte";
  import { app } from "../lib/state.svelte";
  import { call, CallError, system } from "../lib/bridge";
  import { t } from "../lib/i18n";

  let { onkey, onclose }: { onkey: (key: string) => void; onclose: () => void } = $props();

  const CODE_LENGTH = 6;

  let email = $state("");
  let code = $state("");
  // The code went to the address: it can't be edited until "another address" is chosen.
  let sent = $state(false);
  let working = $state(false);
  let error = $state("");
  let codeField = $state<HTMLInputElement>();

  // The address is only checked for looking like one: the server decides the rest.
  const emailReady = $derived(/^[^@\s]+@[^@\s]+\.[^@\s.]{2,}$/.test(email));
  const ready = $derived(!working && (sent ? code.length === CODE_LENGTH : emailReady));

  /** What the server said, in its own words; or what happened to the request. */
  function reason(e: unknown): string {
    const code = e instanceof CallError ? e.code : "";
    if (code === "signin_refused" && e instanceof CallError && e.message) return e.message;
    return t(code === "signin_offline" ? "signin_error_offline" : "signin_error_server");
  }

  async function submit() {
    if (!ready) return;
    working = true;
    error = "";
    try {
      if (!sent) {
        await call("signInSendCode", { email });
        sent = true;
        // Wait for the field to appear.
        setTimeout(() => codeField?.focus());
      } else {
        const { key } = await call<{ key: string }>("signInWithCode", { email, code });
        onkey(key);
      }
    } catch (e) {
      error = reason(e);
    } finally {
      working = false;
    }
  }

  function again() {
    sent = false;
    code = "";
    error = "";
  }
</script>

<Dialog sheet title={t("signin_title")} {onclose}>
  <button
    class="list-item three interactive"
    onclick={() => {
      system.openURL(`https://${app.config.site.domain}/dashboard/install`);
      onclose();
    }}
  >
    <span class="lead primary"><Icon name="language" /></span>
    <span class="grow col">
      <span class="body-large">{t("signin_browser")}</span>
      <span class="body-medium muted">{t("signin_browser_hint", app.config.site.domain)}</span>
    </span>
  </button>
  <hr class="divider" />
  <form
    class="email"
    onsubmit={(e) => {
      e.preventDefault();
      submit();
    }}
  >
    <div class="title-medium">{t("signin_email_title")}</div>
    <div class="body-medium muted hint">{t("signin_email_hint")}</div>
    <label class="field" class:off={sent || working}>
      <span class="field-label">{t("signin_email_label")}</span>
      <!-- svelte-ignore a11y_autofocus -->
      <input
        type="email"
        value={email}
        oninput={(e) => {
          email = e.currentTarget.value.trim();
          error = "";
        }}
        disabled={sent || working}
        autocomplete="email"
        spellcheck="false"
        autofocus
      />
    </label>
    {#if sent}
      <label class="field code" class:off={working}>
        <span class="field-label">{t("signin_code_label")}</span>
        <input
          bind:this={codeField}
          value={code}
          oninput={(e) => {
            code = e.currentTarget.value.replace(/\D/g, "").slice(0, CODE_LENGTH);
            e.currentTarget.value = code;
            error = "";
          }}
          disabled={working}
          inputmode="numeric"
          autocomplete="one-time-code"
          spellcheck="false"
        />
      </label>
    {/if}
    {#if error}
      <div class="body-medium error-text error" role="alert">{error}</div>
    {/if}
    <button class="btn filled large wide interactive enter" type="submit" disabled={!ready}>
      {#if working}<Spinner size={20} stroke={2} />{:else}{t(sent ? "signin_enter" : "signin_get_code")}{/if}
    </button>
    {#if sent}
      <button class="btn text wide interactive" type="button" disabled={working} onclick={again}>{t("signin_again")}</button>
    {/if}
  </form>
</Dialog>

<style>
  .list-item {
    padding: 8px 24px;
    width: 100%;
  }
  .divider {
    margin: 8px 24px;
  }
  .email {
    display: flex;
    flex-direction: column;
    padding: 8px 24px;
    color: var(--on-surface);
  }
  .hint {
    margin: 4px 0 20px;
  }
  .field.code {
    margin-top: 16px;
  }
  .field.off {
    opacity: 0.6;
  }
  .error {
    margin-top: 8px;
  }
  .enter {
    margin-top: 16px;
  }
  .btn.text {
    margin-top: 4px;
  }
</style>
