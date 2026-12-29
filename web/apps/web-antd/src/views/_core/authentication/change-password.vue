<script setup lang="ts">
import { reactive, ref } from 'vue';

import { Form, FormItem, InputPassword, message, Modal } from 'ant-design-vue';

import { changePasswordApi } from '#/api/core/auth';
import { $t } from '#/locales';
import { useAuthStore } from '#/store';

import { isValidNewPassword } from './password';

const emit = defineEmits<{ close: [] }>();
const authStore = useAuthStore();
const saving = ref(false);
const form = reactive({
  confirmPassword: '',
  currentPassword: '',
  newPassword: '',
});

async function submit() {
  if (saving.value) return;
  const { confirmPassword, currentPassword, newPassword } = form;
  if (!currentPassword) {
    message.warning($t('page.auth.currentPasswordRequired'));
    return;
  }
  if (!isValidNewPassword(newPassword)) {
    message.warning($t('page.auth.newPasswordLength'));
    return;
  }
  if (newPassword === currentPassword) {
    message.warning($t('page.auth.passwordMustDiffer'));
    return;
  }
  if (newPassword !== confirmPassword) {
    message.warning($t('page.auth.passwordMismatch'));
    return;
  }
  saving.value = true;
  try {
    await changePasswordApi({ currentPassword, newPassword });
  } catch {
    saving.value = false;
    return;
  }
  emit('close');
  message.success($t('page.auth.passwordChanged'));
  await authStore.clearSession();
}
</script>

<template>
  <Modal
    open
    :title="$t('page.auth.changePassword')"
    :ok-text="$t('page.auth.changePassword')"
    :confirm-loading="saving"
    :cancel-button-props="{ disabled: saving }"
    :closable="!saving"
    :keyboard="!saving"
    :mask-closable="false"
    @cancel="emit('close')"
    @ok="submit"
  >
    <Form :model="form" layout="vertical" :disabled="saving" @finish="submit">
      <FormItem :label="$t('page.auth.currentPassword')" name="currentPassword">
        <InputPassword
          v-model:value="form.currentPassword"
          autocomplete="current-password"
        />
      </FormItem>
      <FormItem
        :label="$t('page.auth.newPassword')"
        :extra="$t('page.auth.newPasswordLength')"
        name="newPassword"
      >
        <InputPassword
          v-model:value="form.newPassword"
          autocomplete="new-password"
        />
      </FormItem>
      <FormItem :label="$t('page.auth.confirmPassword')" name="confirmPassword">
        <InputPassword
          v-model:value="form.confirmPassword"
          autocomplete="new-password"
          @press-enter="submit"
        />
      </FormItem>
    </Form>
    <p class="text-muted-foreground">
      {{ $t('page.auth.passwordChangeNotice') }}
    </p>
  </Modal>
</template>
