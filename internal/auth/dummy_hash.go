package auth

import "golang.org/x/crypto/bcrypt"

// dummyPasswordHash 是固定 cost=10 的 bcrypt 占位哈希（明文为占位串 dummy-not-a-secret），
// 仅用于抹平"用户不存在/临时号"分支与"存在用户+错口令"分支的 bcrypt 计算耗时
// （§S02-20261220 防用户名枚举时序侧信道）。它不对应任何真实账号口令。
const dummyPasswordHash = "$2a$10$IOUxjMPnCivzNw4ilM/AkeXsW43fYScMomJt.WY0Fxade4zFNZfHm"

// loginBcrypt 仅用于 dummy 比较，便于测试注入计数（不改变真实用户比较路径）。
var loginBcrypt = bcrypt.CompareHashAndPassword
