<script lang="ts" setup>
import type { VbenFormSchema } from '@vben/common-ui';
import type { Recordable } from '@vben/types';

import { computed, ref } from 'vue';

import { AuthenticationForgetPassword, z } from '@vben/common-ui';

import { message } from 'ant-design-vue';

import { resetPasswordApi, sendEmailCodeApi } from '#/api/core/auth';
import { $t } from '#/locales';
import { useAuthStore } from '#/store';

import { isValidNewPassword } from './password';

defineOptions({ name: 'ForgetPassword' });

const authStore = useAuthStore();
const loading = ref(false);
const currentStep = ref(1);
const email = ref('');

// 当前步骤的表单配置
const formSchema = computed((): VbenFormSchema[] => {
  if (currentStep.value === 1) {
    // 步骤1：邮箱验证
    return [
      {
        component: 'VbenInput',
        componentProps: {
          autocomplete: 'email',
          class: 'h-12',
          placeholder: $t('page.auth.email'),
          type: 'email',
        },
        defaultValue: email.value,
        fieldName: 'email',
        label: $t('page.auth.email'),
        rules: z
          .string()
          .email({ message: $t('page.auth.emailFormatInvalid') }),
      },
    ];
  }
  // 步骤2：验证码和新密码
  return [
    {
      component: 'VbenInput',
      componentProps: {
        autocomplete: 'one-time-code',
        class: 'h-12',
        inputmode: 'numeric',
        maxlength: 6,
        placeholder: $t('page.auth.verificationCode'),
      },
      fieldName: 'code',
      label: $t('page.auth.verificationCode'),
      rules: z
        .string()
        .regex(/^\d{6}$/, $t('page.auth.verificationCodeLength')),
    },
    {
      component: 'VbenInputPassword',
      componentProps: {
        autocomplete: 'new-password',
        class: 'h-12',
        passwordStrength: true,
        placeholder: $t('page.auth.enterNewPassword'),
      },
      fieldName: 'newPassword',
      label: $t('page.auth.newPassword'),
      renderComponentContent() {
        return {
          strengthText: () => $t('page.auth.passwordStrength'),
        };
      },
      rules: z
        .string()
        .refine(isValidNewPassword, $t('page.auth.newPasswordLength')),
    },
    {
      component: 'VbenInputPassword',
      componentProps: {
        autocomplete: 'new-password',
        class: 'h-12',
        placeholder: $t('page.auth.confirmPassword'),
      },
      dependencies: {
        rules(values) {
          return z.string().refine((value) => value === values.newPassword, {
            message: $t('page.auth.passwordMismatch'),
          });
        },
        triggerFields: ['newPassword'],
      },
      fieldName: 'confirmPassword',
      label: $t('page.auth.confirmPassword'),
    },
  ];
});

async function handleSubmit(values: Recordable<any>) {
  if (loading.value) return;
  loading.value = true;
  try {
    if (currentStep.value === 1) {
      await sendEmailCodeApi({
        email: values.email,
        purpose: 'reset-password',
      });
      email.value = values.email;
      currentStep.value = 2;
    } else {
      await resetPasswordApi({
        code: values.code,
        email: email.value,
        newPassword: values.newPassword,
      });
      message.success($t('page.auth.passwordResetSuccess'));
      await authStore.clearSession();
    }
  } catch {
    // The request interceptor displays the error; keep the current step.
  } finally {
    loading.value = false;
  }
}

// 返回上一步
const goBack = () => {
  if (currentStep.value > 1) {
    currentStep.value = 1;
  }
};

// 获取当前步骤的标题和副标题
const stepTitle = computed(() => {
  return currentStep.value === 1
    ? $t('page.auth.resetPassword')
    : $t('page.auth.setNewPassword');
});

const stepSubtitle = computed(() => {
  return currentStep.value === 1
    ? $t('page.auth.enterEmailToSendCode')
    : $t('page.auth.codeSentTo', { email: email.value });
});

const buttonText = computed(() => {
  return currentStep.value === 1
    ? $t('page.auth.sendVerificationCode')
    : $t('page.auth.resetPassword');
});
</script>

<template>
  <AuthenticationForgetPassword
    :key="currentStep"
    :form-schema="formSchema"
    :loading="loading"
    :submit-button-text="buttonText"
    @submit="handleSubmit"
  >
    <template #title>{{ stepTitle }}</template>
    <template #subTitle>
      <span class="break-words">{{ stepSubtitle }}</span>
      <template v-if="currentStep === 2">
        <button
          :disabled="loading"
          class="text-primary ml-1 hover:underline"
          type="button"
          @click="goBack"
        >
          {{ $t('page.auth.changeEmail') }}
        </button>
        <span class="mt-2 block">{{ $t('page.auth.newPasswordLength') }}</span>
      </template>
    </template>
  </AuthenticationForgetPassword>
</template>
