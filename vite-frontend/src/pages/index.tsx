import { useState, useEffect } from "react";
import toast from "react-hot-toast";
import { Turnstile } from "@marsidev/react-turnstile";
import { motion } from "framer-motion";

import { Card, CardBody, CardHeader } from "@/shadcn-bridge/heroui/card";
import { Input } from "@/shadcn-bridge/heroui/input";
import { Button } from "@/shadcn-bridge/heroui/button";
import { Checkbox } from "@/shadcn-bridge/heroui/checkbox";
import {
  Modal,
  ModalContent,
  ModalHeader,
  ModalBody,
  ModalFooter,
} from "@/shadcn-bridge/heroui/modal";
import { title } from "@/components/primitives";
import DefaultLayout from "@/layouts/default";
import { login, register, LoginData, getConfigByName, getLicenseInfo } from "@/api";
import { writeLoginSession } from "@/utils/session";
import { useWebViewMode } from "@/hooks/useWebViewMode";
import { requestPanelAddresses } from "@/utils/panel";

interface LoginForm {
  username: string;
  password: string;
}

export default function IndexPage() {
  const [form, setForm] = useState<LoginForm>({
    username: "",
    password: "",
  });
  const [errors, setErrors] = useState<Partial<LoginForm>>({});
  const [loading, setLoading] = useState(false);
  const { isWebView } = useWebViewMode();
  const [siteKey, setSiteKey] = useState("");
  const [regSiteKey, setRegSiteKey] = useState("");

  const [registerOpen, setRegisterOpen] = useState(false);
  const [registerForm, setRegisterForm] = useState({
    user: "",
    password: "",
    confirm: "",
  });
  const [registerErrors, setRegisterErrors] = useState<
    Partial<typeof registerForm>
  >({});
  const [registerLoading, setRegisterLoading] = useState(false);
  const [regEnabled, setRegEnabled] = useState(true);

  const [addressMissing, setAddressMissing] = useState(false);
  const [showPassword, setShowPassword] = useState(false);
  const [remember, setRemember] = useState(
    () => localStorage.getItem("remember_me") === "true",
  );

  useEffect(() => {
    if (remember) {
      const savedUser = localStorage.getItem("saved_username") || "";
      const savedPass = localStorage.getItem("saved_password") || "";

      if (savedUser) {
        setForm({ username: savedUser, password: savedPass });
      }
    }
  }, []);

  useEffect(() => {
    if (!isWebView) return;
    requestPanelAddresses().then((addresses) => {
      if (!addresses || addresses.length === 0) {
        setAddressMissing(true);
      }
    });
  }, [isWebView]);

  const [captchaEnabled, setCaptchaEnabled] = useState(false);
  const [showLoginCaptcha, setShowLoginCaptcha] = useState(false);
  const [loginCaptchaToken, setLoginCaptchaToken] = useState("");

  const [regCaptchaEnabled, setRegCaptchaEnabled] = useState(false);
  const [showRegCaptcha, setShowRegCaptcha] = useState(false);
  const [regCaptchaId, setRegCaptchaId] = useState("");

  useEffect(() => {
    getConfigByName("registration_enabled")
      .then((res) => {
        if (res.code === 0 && res.data) {
          const v = res.data.value;

          setRegEnabled(v === "1" || v === "true");
        }
      })
      .catch(() => {});
    getConfigByName("register_captcha_enabled")
      .then((res) => {
        if (res.code === 0 && res.data) {
          setRegCaptchaEnabled(res.data.value === "true");
        }
      })
      .catch(() => {});
    getConfigByName("captcha_enabled")
      .then((res) => {
        if (res.code === 0 && res.data) {
          setCaptchaEnabled(res.data.value === "true");
        }
      })
      .catch(() => {});
    getConfigByName("cloudflare_site_key")
      .then((res) => {
        if (res.code === 0 && res.data && res.data.value) {
          setSiteKey(res.data.value);
        }
      })
      .catch(() => {});
  }, []);

  const validateForm = (): boolean => {
    const newErrors: Partial<LoginForm> = {};

    if (!form.username.trim()) {
      newErrors.username = "请输入用户名";
    }
    if (!form.password.trim()) {
      newErrors.password = "请输入密码";
    } else if (form.password.length < 6) {
      newErrors.password = "密码长度至少6位";
    }
    setErrors(newErrors);

    return Object.keys(newErrors).length === 0;
  };

  const handleInputChange = (field: keyof LoginForm, value: string) => {
    setForm((prev) => ({ ...prev, [field]: value }));
    if (errors[field]) {
      setErrors((prev) => ({ ...prev, [field]: undefined }));
    }
  };

  const redirectAfterLogin = async () => {
    const host = window.location.hostname.replace(/^\[|\]$/g, "");
    const isDirectIP = /^\d{1,3}(\.\d{1,3}){3}$/.test(host) || host.includes(":");
    if (isDirectIP) {
      try {
        const info = await getLicenseInfo();
        if (info.code === 0 && info.data?.tier === "blocked") {
          toast.error("授权无效，请先在「授权配置」中修改域名", {
            duration: 5000,
          });
          window.location.href = "/config";
          return;
        }
      } catch {
        // 授权信息不可用时按常规入口进入
      }
    }
    window.location.href = "/dashboard";
  };

  const performLogin = async (captchaToken?: string) => {
    try {
      const loginData: LoginData = {
        username: form.username.trim(),
        password: form.password,
        captchaId: captchaToken || loginCaptchaToken || "",
      };

      const response = await login(loginData);

      if (response.code !== 0) {
        toast.error(response.msg || "登录失败");
        if (response.code === 403 && (response.msg || "").includes("域名不匹配")) {
          toast.error("请改用服务器 IP:端口 登录，再到「设置 → 授权配置」修改域名", {
            duration: 6000,
          });
        }
        if (captchaEnabled && siteKey) {
          setLoginCaptchaToken("");
        }

        return;
      }

      if (response.data.isDefaultAdmin) {
        writeLoginSession(response.data);
        saveCredentials();
        toast("正在使用默认密码登录请尽快修改", {
          icon: "⚠️",
          duration: 5000,
        });
        await redirectAfterLogin();

        return;
      }

      writeLoginSession(response.data);
      saveCredentials();
      toast.success("登录成功");
      await redirectAfterLogin();
    } catch {
      toast.error("网络错误，请稍后重试");
    } finally {
      setLoading(false);
    }
  };

  const handleLogin = async () => {
    if (!validateForm()) return;

    if (captchaEnabled && siteKey && !loginCaptchaToken) {
      setShowLoginCaptcha(true);

      return;
    }

    setLoading(true);
    await performLogin();
  };

  const handleKeyPress = (e: React.KeyboardEvent) => {
    if (e.key === "Enter" && !loading) {
      handleLogin();
    }
  };

  const saveCredentials = () => {
    if (remember) {
      localStorage.setItem("remember_me", "true");
      localStorage.setItem("saved_username", form.username);
      localStorage.setItem("saved_password", form.password);
    } else {
      localStorage.removeItem("remember_me");
      localStorage.removeItem("saved_username");
      localStorage.removeItem("saved_password");
    }
  };

  const performRegister = async (captchaToken?: string) => {
    setRegisterLoading(true);
    try {
      const res = await register({
        user: registerForm.user.trim(),
        password: registerForm.password,
        captchaId: captchaToken || regCaptchaId || "",
      });

      if (res.code === 0) {
        writeLoginSession(res.data);
        toast.success("注册成功");
        setRegisterOpen(false);
        setRegCaptchaId("");
        window.location.href = "/dashboard";
      } else {
        toast.error(res.msg || "注册失败");
      }
    } catch {
      toast.error("网络错误");
    } finally {
      setRegisterLoading(false);
    }
  };

  const handleRegister = async () => {
    const errs: Partial<typeof registerForm> = {};

    if (!registerForm.user.trim()) errs.user = "请输入用户名";
    if (!registerForm.password) errs.password = "请输入密码";
    else if (registerForm.password.length < 6)
      errs.password = "密码长度至少6位";
    if (registerForm.password !== registerForm.confirm)
      errs.confirm = "两次密码不一致";
    setRegisterErrors(errs);
    if (Object.keys(errs).length > 0) return;

    if (regCaptchaEnabled && regSiteKey && !regCaptchaId) {
      setShowRegCaptcha(true);

      return;
    }

    await performRegister();
  };

  const getTurnstileTheme = (): "light" | "dark" | "auto" => {
    if (
      document.documentElement.classList.contains("dark") ||
      document.documentElement.getAttribute("data-theme") === "dark" ||
      window.matchMedia("(prefers-color-scheme: dark)").matches
    ) {
      return "dark";
    }

    return "light";
  };

  return (
    <DefaultLayout>
      <section className="flex flex-col items-center flex-1">
        <motion.div
          animate={{ opacity: 1, y: 0 }}
          className="w-full max-w-md px-4 sm:px-0 flex-1 flex flex-col justify-center"
          initial={{ opacity: 0, y: 24 }}
          transition={{ duration: 0.35, ease: [0.25, 0.46, 0.45, 0.94] }}
        >
          <Card className="w-full">
            <CardHeader className="pb-0 pt-6 px-6 flex-col items-center gap-3">
              <h1 className={title({ size: "sm" })}>登陆</h1>
              <p className="text-small text-default-500">请输入您的账号信息</p>
            </CardHeader>
            <CardBody className="px-6 py-6">
              <div className="flex flex-col gap-4">
                {addressMissing && (
                  <div className="flex items-start gap-2 p-3 rounded-lg bg-amber-50 dark:bg-amber-950/40 border border-amber-200 dark:border-amber-800 text-sm text-amber-700 dark:text-amber-300">
                    <svg
                      className="w-5 h-5 flex-shrink-0 mt-0.5"
                      fill="none"
                      stroke="currentColor"
                      viewBox="0 0 24 24"
                    >
                      <path
                        d="M12 9v2m0 4h.01m-6.938 4h13.856c1.54 0 2.502-1.667 1.732-3L13.732 4c-.77-1.333-2.694-1.333-3.464 0L3.34 16c-.77 1.333.192 3 1.732 3z"
                        strokeLinecap="round"
                        strokeLinejoin="round"
                        strokeWidth={2}
                      />
                    </svg>
                    <span>未添加服务器地址，请点击右上角设置按钮添加</span>
                  </div>
                )}
                <Input
                  errorMessage={errors.username}
                  isDisabled={loading}
                  isInvalid={!!errors.username}
                  label="用户名"
                  placeholder="请输入用户名"
                  value={form.username}
                  variant="bordered"
                  onChange={(e) =>
                    handleInputChange("username", e.target.value)
                  }
                  onKeyDown={handleKeyPress}
                />
                <Input
                  endContent={
                    <button
                      aria-label={showPassword ? "隐藏密码" : "显示密码"}
                      className="flex items-center justify-center bg-transparent p-0 border-0 outline-none cursor-pointer text-gray-400 hover:text-gray-600 dark:hover:text-gray-300"
                      tabIndex={-1}
                      type="button"
                      onClick={() => setShowPassword(!showPassword)}
                    >
                      {showPassword ? (
                        <svg
                          className="w-5 h-5"
                          fill="none"
                          stroke="currentColor"
                          viewBox="0 0 24 24"
                        >
                          <path
                            d="M13.875 18.825A10.05 10.05 0 0112 19c-4.478 0-8.268-2.943-9.543-7a9.97 9.97 0 011.563-3.029m5.858.908a3 3 0 114.243 4.243M9.878 9.878l4.242 4.242M9.88 9.88l-3.29-3.29m7.532 7.532l3.29 3.29M3 3l3.59 3.59m0 0A9.953 9.953 0 0112 5c4.478 0 8.268 2.943 9.543 7a10.025 10.025 0 01-4.132 5.411m0 0L21 21"
                            strokeLinecap="round"
                            strokeLinejoin="round"
                            strokeWidth={1.5}
                          />
                        </svg>
                      ) : (
                        <svg
                          className="w-5 h-5"
                          fill="none"
                          stroke="currentColor"
                          viewBox="0 0 24 24"
                        >
                          <path
                            d="M15 12a3 3 0 11-6 0 3 3 0 016 0z"
                            strokeLinecap="round"
                            strokeLinejoin="round"
                            strokeWidth={1.5}
                          />
                          <path
                            d="M2.458 12C3.732 7.943 7.523 5 12 5c4.478 0 8.268 2.943 9.542 7-1.274 4.057-5.064 7-9.542 7-4.477 0-8.268-2.943-9.542-7z"
                            strokeLinecap="round"
                            strokeLinejoin="round"
                            strokeWidth={1.5}
                          />
                        </svg>
                      )}
                    </button>
                  }
                  isDisabled={loading}
                  isInvalid={!!errors.password}
                  label="密码"
                  placeholder="请输入密码"
                  type={showPassword ? "text" : "password"}
                  value={form.password}
                  variant="bordered"
                  onChange={(e) =>
                    handleInputChange("password", e.target.value)
                  }
                  onKeyDown={handleKeyPress}
                />
                <Checkbox isSelected={remember} onValueChange={setRemember}>
                  记住用户名密码
                </Checkbox>
                <Button
                  className="mt-2"
                  color="primary"
                  disabled={loading}
                  isLoading={loading}
                  size="lg"
                  onPress={handleLogin}
                >
                  {loading ? "登录中..." : "登录"}
                </Button>
                {captchaEnabled && siteKey && showLoginCaptcha && (
                  <div className="flex justify-center py-2">
                    <Turnstile
                      options={{ theme: getTurnstileTheme() }}
                      siteKey={siteKey}
                      onError={() => {
                        toast.error("验证失败，请刷新重试");
                        setLoginCaptchaToken("");
                      }}
                      onExpire={() => setLoginCaptchaToken("")}
                      onSuccess={(token) => {
                        setLoginCaptchaToken(token);
                        setLoading(true);
                        void performLogin(token);
                      }}
                    />
                  </div>
                )}
                {regEnabled && (
                  <div className="text-center mt-2">
                    <button
                      className="text-sm text-primary hover:underline"
                      type="button"
                      onClick={() => setRegisterOpen(true)}
                    >
                      没有账号？立即注册
                    </button>
                  </div>
                )}
              </div>
            </CardBody>
          </Card>
        </motion.div>

        <p className="mt-auto text-center py-4 text-xs text-gray-600 dark:text-white">
          Powered by{" "}
          <a
            className="text-gray-600 dark:text-white hover:text-gray-600 dark:hover:text-gray-300"
            href="https://github.com/abai569/FLOX"
            rel="noopener noreferrer"
            target="_blank"
          >
            Flox
          </a>
        </p>

        <Modal
          isOpen={registerOpen}
          placement="center"
          onOpenChange={(open) => {
            if (!open) {
              setRegisterOpen(false);
              setRegisterForm({ user: "", password: "", confirm: "" });
              setRegisterErrors({});
              setRegCaptchaId("");
              setRegSiteKey("");
            }
          }}
        >
          <ModalContent>
            <ModalHeader>注册账号</ModalHeader>
            <ModalBody>
              <div className="flex flex-col gap-4">
                <Input
                  errorMessage={registerErrors.user}
                  isInvalid={!!registerErrors.user}
                  label="用户名"
                  placeholder="请输入用户名"
                  value={registerForm.user}
                  variant="bordered"
                  onChange={(e) =>
                    setRegisterForm((p) => ({ ...p, user: e.target.value }))
                  }
                />
                <Input
                  errorMessage={registerErrors.password}
                  isInvalid={!!registerErrors.password}
                  label="密码"
                  placeholder="请输入密码"
                  type="password"
                  value={registerForm.password}
                  variant="bordered"
                  onChange={(e) =>
                    setRegisterForm((p) => ({ ...p, password: e.target.value }))
                  }
                />
                <Input
                  errorMessage={registerErrors.confirm}
                  isInvalid={!!registerErrors.confirm}
                  label="确认密码"
                  placeholder="再次输入密码"
                  type="password"
                  value={registerForm.confirm}
                  variant="bordered"
                  onChange={(e) =>
                    setRegisterForm((p) => ({ ...p, confirm: e.target.value }))
                  }
                />
                {regCaptchaEnabled && regSiteKey && showRegCaptcha && (
                  <div className="flex justify-center py-2">
                    <Turnstile
                      options={{ theme: getTurnstileTheme() }}
                      siteKey={regSiteKey}
                      onError={() => {
                        toast.error("验证失败，请刷新重试");
                        setRegCaptchaId("");
                      }}
                      onExpire={() => setRegCaptchaId("")}
                      onSuccess={(token) => {
                        setRegCaptchaId(token);
                        setRegisterLoading(true);
                        void performRegister(token);
                      }}
                    />
                  </div>
                )}
              </div>
            </ModalBody>
            <ModalFooter>
              <Button
                variant="flat"
                onPress={() => {
                  setRegisterOpen(false);
                  setRegisterForm({ user: "", password: "", confirm: "" });
                  setRegisterErrors({});
                  setRegCaptchaId("");
                  setRegSiteKey("");
                }}
              >
                取消
              </Button>
              <Button
                color="primary"
                isLoading={registerLoading}
                onPress={handleRegister}
              >
                注册
              </Button>
            </ModalFooter>
          </ModalContent>
        </Modal>
      </section>
    </DefaultLayout>
  );
}
