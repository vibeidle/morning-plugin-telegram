import accountAddBot from "./account-add-bot.js";
import accountAuth2FA from "./account-auth-2fa.js";
import accountAuthPhoneCode from "./account-auth-phone-code.js";
import accountAuthPhoneResend from "./account-auth-phone-resend.js";
import accountAuthPhoneStart from "./account-auth-phone-start.js";
import accountAuthQRCancel from "./account-auth-qr-cancel.js";
import accountAuthQRPoll from "./account-auth-qr-poll.js";
import accountAuthQRStart from "./account-auth-qr-start.js";
import accountControl from "./account-control.js";
import accountVerifyBot from "./account-verify-bot.js";
import daemonControl from "./daemon-control.js";
import doctor from "./doctor.js";
import engineInstall from "./engine-install.js";
import engineUpdate from "./engine-update.js";
import proxyGet from "./proxy-get.js";
import proxySet from "./proxy-set.js";
import proxyTest from "./proxy-test.js";
import status from "./status.js";
import storageClean from "./storage-clean.js";
import storageStats from "./storage-stats.js";

export {
  accountAddBot as "account-add-bot",
  accountAuth2FA as "account-auth-2fa",
  accountAuthPhoneCode as "account-auth-phone-code",
  accountAuthPhoneResend as "account-auth-phone-resend",
  accountAuthPhoneStart as "account-auth-phone-start",
  accountAuthQRCancel as "account-auth-qr-cancel",
  accountAuthQRPoll as "account-auth-qr-poll",
  accountAuthQRStart as "account-auth-qr-start",
  accountControl as "account-control",
  accountVerifyBot as "account-verify-bot",
  daemonControl as "daemon-control",
  doctor,
  engineInstall as "engine-install",
  engineUpdate as "engine-update",
  proxyGet as "proxy-get",
  proxySet as "proxy-set",
  proxyTest as "proxy-test",
  status,
  storageClean as "storage-clean",
  storageStats as "storage-stats",
};
