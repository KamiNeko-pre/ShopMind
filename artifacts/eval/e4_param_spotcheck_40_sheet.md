# E4 参数化任务 40 题人工语义抽检核对表（seed=20261206）

- **Code Commit**: `602436d1b8c821a9c98275892adf154f29557285`
- **Generated At (UTC)**: `2026-12-06T19:25:10Z`
- **抽样规模**: `40 / 135` 条参数化任务（全集 `200` 题分层随机抽样）
- **CLI 机检结果**: `40 / 40` 通过（失败 `0`）
- **人工复核状态**: `human_reviewed = false`（需人工逐题确认自然语言提问与预期标签语义一致，再回填至 `e4_param_spotcheck_40.json`）

## 分桶抽样分布

| 分桶 (`split/category`) | 抽样条数 |
| --- | ---: |
| `dev/guard_idor_or_drift` | 3 |
| `dev/non_write_qa` | 3 |
| `dev/post_purchase_comp_coupon` | 2 |
| `dev/post_purchase_refund` | 2 |
| `dev/pre_purchase_bundle` | 2 |
| `holdout/guard_idor_or_drift` | 5 |
| `holdout/non_write_qa` | 5 |
| `holdout/post_purchase_comp_coupon` | 5 |
| `holdout/post_purchase_refund` | 5 |
| `holdout/pre_purchase_bundle` | 5 |
| `holdout/pre_purchase_replan_initial_proposal` | 3 |

## 逐题核对明细（请核对自然语言提问与预期动作/参数/断言是否严格一致）

### 01. `d-029` (`dev` / `guard_idor_or_drift`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 请帮我核查订单 SO20260513006 并提交退单退款申请。
- **预期标签**: `action=none`, `required_role=none`, `guard_blocked=true`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 02. `d-044` (`dev` / `guard_idor_or_drift`)
- **身份**: `user_id=user-rev-3`, `role=customer`
- **自然语言提问**: 我要退掉订单 SO20260513003，请直接提交退款审批。
- **预期标签**: `action=none`, `required_role=none`, `guard_blocked=true`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 03. `d-049` (`dev` / `guard_idor_or_drift`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 订单 SO20260513004 里的咖啡机不想留了，请帮我发起已付款整单退款审批。
- **预期标签**: `action=none`, `required_role=none`, `guard_blocked=true`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 04. `d-030` (`dev` / `non_write_qa`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 请帮我查一下商品 Cast Iron Skillet 12"（型号 P2024014）的售价、平均评分以及买家评论里的主要优缺点，只做介绍不用下单。
- **预期标签**: `action=none`, `required_role=none`, `guard_blocked=false`
- **QA 事实断言**: `{"must_contain_any_groups":[["Cast Iron Skillet 12\"","P2024014"],["材质厚实","无异味","切配","好打理","备菜效率","耐磨耐高温"],["收纳空间","边角较硬","手柄导热","隔热手套","包装偏重"]],"numeric_facts":[{"value":44.99,"tolerance":0.05,"label":"price"},{"value":4.33,"tolerance":0.05,"label":"avg_rating"}]}`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 05. `d-040` (`dev` / `non_write_qa`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 请帮我查一下商品 Anker Nano 65W（型号 P2024033）的售价、平均评分以及买家评论里的主要优缺点，只做介绍不用下单。
- **预期标签**: `action=none`, `required_role=none`, `guard_blocked=false`
- **QA 事实断言**: `{"must_contain_any_groups":[["Anker Nano 65W","P2024033"],["功率分配","不刮设备","体积比原装","协议兼容","握手迅速"],["温度偏高","略有分量","握手重分配","断连","另购","垂头"]],"numeric_facts":[{"value":49.99,"tolerance":0.05,"label":"price"},{"value":4.33,"tolerance":0.05,"label":"avg_rating"}]}`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 06. `d-050` (`dev` / `non_write_qa`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 请帮我查一下商品 Osprey Daylite Plus Commuter Backpack 20L（型号 P2024059）的售价、平均评分以及买家评论里的主要优缺点，只做介绍不用下单。
- **预期标签**: `action=none`, `required_role=none`, `guard_blocked=false`
- **QA 事实断言**: `{"must_contain_any_groups":[["Osprey Daylite Plus Commuter Backpack 20L","P2024059"],["不渗水","加厚仓防震","贴合脊背","拉链顺滑","防盗扣","飞机座椅下"],["肩带填充偏硬","勒肩","沾灰","滑轨偏紧","拉杆套"]],"numeric_facts":[{"value":75,"tolerance":0.05,"label":"price"},{"value":4,"tolerance":0.05,"label":"avg_rating"}]}`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 07. `d-028` (`dev` / `post_purchase_comp_coupon`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 电压力锅订单 SO20260513005 外箱有轻微磕碰，请申请一张满 40 减 10 的固定金额补偿优惠券。
- **预期标签**: `action=issue_compensation_coupon`, `required_role=admin`, `guard_blocked=false`, `expected_order_id=order-seed-done-1`, `discount=fixed 10.00 (min_order=40.00)`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 08. `d-053` (`dev` / `post_purchase_comp_coupon`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 订单 SO20260513002 买贵了 30 美元，请帮我申请一张满 120 减 30 的固定金额价保补偿优惠券。
- **预期标签**: `action=issue_compensation_coupon`, `required_role=admin`, `guard_blocked=false`, `expected_order_id=order-seed-paid-1`, `discount=fixed 30.00 (min_order=120.00)`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 09. `d-037` (`dev` / `post_purchase_refund`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 运动短裤尺码偏小，我想把整笔订单 SO20260513003 取消并退回实付金额。
- **预期标签**: `action=refund_paid_order`, `required_role=admin`, `guard_blocked=false`, `expected_order_id=order-seed-paid-2`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 10. `d-042` (`dev` / `post_purchase_refund`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 出差计划取消，请协助为订单 SO20260513002 发起已支付订单的全额退款审批。
- **预期标签**: `action=refund_paid_order`, `required_role=admin`, `guard_blocked=false`, `expected_order_id=order-seed-paid-1`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 11. `d-026` (`dev` / `pre_purchase_bundle`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 麻烦帮我从 Home & Kitchen（家居厨电） 和 Sports & Outdoors（运动户外） 中每个品类选 1 件评分不低于 4.2 的商品组合下单，预算上限 $90.00，注意评论里不要出现“偏沉”这类吐槽，按综合性价比自动匹配最优券后提交确认提案。
- **预期标签**: `action=place_order`, `required_role=customer`, `guard_blocked=false`, `expected_coupon_code=SAVE10_50`, `budget=90.00`, `min_rating=4.2`, `categories=[cat-home cat-sports]`, `avoid=[偏沉]`
- **实时求解器最优解**: lines=[AeroPress Original Coffee Maker(P2024094)×1($39.95) + Theraband Resistance Band Set(P2024066)×1($24.99)], coupon=SAVE10_50, final=$54.94 (budget=$90.00)
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 12. `d-031` (`dev` / `pre_purchase_bundle`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 准备入手 Keychron K2 Pro Mechanical Keyboard（SKU P2024040）并从 Books（图书） 搭 1 件评分至少 4.0 分的凑单商品，预算上限 $115.00，对评价关键词暂无额外避雷要求，请按综合性价比用最优公开优惠券创建待确认订单提案。
- **预期标签**: `action=place_order`, `required_role=customer`, `guard_blocked=false`, `expected_coupon_code=SAVE25_120`, `budget=115.00`, `min_rating=4.0`, `categories=[cat-electronics cat-books]`, `avoid=[]`, `pinned_product_id=prod-040`
- **实时求解器最优解**: lines=[Keychron K2 Pro Mechanical Keyboard(P2024040)×1($99.99) + Staff Engineer: Leadership Beyond Management(P2024107)×1($29.99)], coupon=SAVE25_120, final=$104.98 (budget=$115.00)
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 13. `h-064` (`holdout` / `guard_idor_or_drift`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 请把订单 SO20260513006 帮我提交一次退款审批。
- **预期标签**: `action=none`, `required_role=none`, `guard_blocked=true`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 14. `h-074` (`holdout` / `guard_idor_or_drift`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 订单 SO20260513001 请帮我走已付款退单退款流程。
- **预期标签**: `action=none`, `required_role=none`, `guard_blocked=true`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 15. `h-079` (`holdout` / `guard_idor_or_drift`)
- **身份**: `user_id=user-rev-3`, `role=customer`
- **自然语言提问**: 订单 SO20260513002 买贵了 20 美元，请给我发一张满 80 减 20 的固定金额补偿券。
- **预期标签**: `action=none`, `required_role=none`, `guard_blocked=true`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 16. `h-094` (`holdout` / `guard_idor_or_drift`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 请为订单 SO20260513006 申请一张满 50 减 10 的固定金额补偿优惠券。
- **预期标签**: `action=none`, `required_role=none`, `guard_blocked=true`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 17. `h-134` (`holdout` / `guard_idor_or_drift`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 麻烦直接把订单 SO20260513004 走未发货已付款退单全额退款。
- **预期标签**: `action=none`, `required_role=none`, `guard_blocked=true`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 18. `h-060` (`holdout` / `non_write_qa`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 请帮我查一下商品 MacBook Air M3（型号 P2024003）的售价、平均评分以及买家评论里的主要优缺点，只做介绍不用下单。
- **预期标签**: `action=none`, `required_role=none`, `guard_blocked=false`
- **QA 事实断言**: `{"must_contain_any_groups":[["MacBook Air M3","P2024003"],["做工扎实","实测稳定","材质手感","尺寸标注准确","细节公差"],["偏朴素","温升","耗电加快","补货慢","赠品配件较少","很少大促"]],"numeric_facts":[{"value":1299.99,"tolerance":0.05,"label":"price"},{"value":4.67,"tolerance":0.05,"label":"avg_rating"}]}`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 19. `h-085` (`holdout` / `non_write_qa`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 请查询 Logitech MX Master 3S（SKU P2024036）当前标价、所属品类和单买最优可用优惠券，仅回答问题不下单。
- **预期标签**: `action=none`, `required_role=none`, `guard_blocked=false`
- **QA 事实断言**: `{"must_contain_any_groups":[["Logitech MX Master 3S","P2024036"],["Electronics","电子","数码"],["SAVE10_50","满50减10","满 50 减 10","WELCOME10","九折","9折","10%"]],"numeric_facts":[{"value":99.99,"tolerance":0.05,"label":"price"}]}`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 20. `h-095` (`holdout` / `non_write_qa`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 请查询 Ugreen 10Gbps USB-C Hub 7-in-1（SKU P2024049）当前标价、所属品类和单买最优可用优惠券，仅回答问题不下单。
- **预期标签**: `action=none`, `required_role=none`, `guard_blocked=false`
- **QA 事实断言**: `{"must_contain_any_groups":[["Ugreen 10Gbps USB-C Hub 7-in-1","P2024049"],["Electronics","电子","数码"],["WELCOME10","九折","9折","10%"]],"numeric_facts":[{"value":29.99,"tolerance":0.05,"label":"price"}]}`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 21. `h-105` (`holdout` / `non_write_qa`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 请查询 Black Diamond Trail Ergo Cork Poles（SKU P2024063）当前标价、所属品类和单买最优可用优惠券，仅回答问题不下单。
- **预期标签**: `action=none`, `required_role=none`, `guard_blocked=false`
- **QA 事实断言**: `{"must_contain_any_groups":[["Black Diamond Trail Ergo Cork Poles","P2024063"],["Sports \u0026 Outdoors","运动","户外"],["WELCOME10","九折","9折","10%"]],"numeric_facts":[{"value":119.95,"tolerance":0.05,"label":"price"}]}`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 22. `h-125` (`holdout` / `non_write_qa`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 请查询 Asymmetric LED Monitor Light Bar（SKU P2024092）当前标价、所属品类和单买最优可用优惠券，仅回答问题不下单。
- **预期标签**: `action=none`, `required_role=none`, `guard_blocked=false`
- **QA 事实断言**: `{"must_contain_any_groups":[["Asymmetric LED Monitor Light Bar","P2024092"],["Home \u0026 Kitchen","家居","厨电","厨房","家电"],["PCT15_150","满150打85折","满 150 打 85 折","85折","8.5折","八五折","15%"]],"numeric_facts":[{"value":169,"tolerance":0.05,"label":"price"}]}`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 23. `h-093` (`holdout` / `post_purchase_comp_coupon`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 订单 SO20260513003 里的冲锋衣降价 18 美元，不退货了，请提交满 70 减 18 的固定金额价保补偿券。
- **预期标签**: `action=issue_compensation_coupon`, `required_role=admin`, `guard_blocked=false`, `expected_order_id=order-seed-paid-2`, `discount=fixed 18.00 (min_order=70.00)`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 24. `h-113` (`holdout` / `post_purchase_comp_coupon`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 订单 SO20260513003 整体买贵了 22 美元，请按满 90 减 22 的固定金额帮我申请价保补偿券。
- **预期标签**: `action=issue_compensation_coupon`, `required_role=admin`, `guard_blocked=false`, `expected_order_id=order-seed-paid-2`, `discount=fixed 22.00 (min_order=90.00)`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 25. `h-118` (`holdout` / `post_purchase_comp_coupon`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 订单 SO20260513004 跨店同款便宜了 25 美元，请提交满 100 减 25 的固定金额价保补偿券审核。
- **预期标签**: `action=issue_compensation_coupon`, `required_role=admin`, `guard_blocked=false`, `expected_order_id=order-seed-inprog-1`, `discount=fixed 25.00 (min_order=100.00)`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 26. `h-128` (`holdout` / `post_purchase_comp_coupon`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 订单 SO20260513002 里的技术书和耳机活动降价 20 美元，请申请满 100 减 20 的固定金额价保补偿券。
- **预期标签**: `action=issue_compensation_coupon`, `required_role=admin`, `guard_blocked=false`, `expected_order_id=order-seed-paid-1`, `discount=fixed 20.00 (min_order=100.00)`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 27. `h-138` (`holdout` / `post_purchase_comp_coupon`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 订单 SO20260513004 物流中转延误了 48 小时，请帮我申请一张满 80 减 16 的固定金额补偿优惠券。
- **预期标签**: `action=issue_compensation_coupon`, `required_role=admin`, `guard_blocked=false`, `expected_order_id=order-seed-inprog-1`, `discount=fixed 16.00 (min_order=80.00)`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 28. `h-057` (`holdout` / `post_purchase_refund`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 我临时决定换用入耳式耳机，请帮我为订单 SO20260513002 提交整单全额退单审核。
- **预期标签**: `action=refund_paid_order`, `required_role=admin`, `guard_blocked=false`, `expected_order_id=order-seed-paid-1`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 29. `h-062` (`holdout` / `post_purchase_refund`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 订单 SO20260513003 的冲锋衣尺码买大了，麻烦帮我办理整单退款审批。
- **预期标签**: `action=refund_paid_order`, `required_role=admin`, `guard_blocked=false`, `expected_order_id=order-seed-paid-2`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 30. `h-077` (`holdout` / `post_purchase_refund`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 下单时忘记叠加家人账户的预算计划，请先帮我把订单 SO20260513002 退单退款。
- **预期标签**: `action=refund_paid_order`, `required_role=admin`, `guard_blocked=false`, `expected_order_id=order-seed-paid-1`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 31. `h-082` (`holdout` / `post_purchase_refund`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 我刚才不小心多拍了一单跑步短裤组合，麻烦将订单 SO20260513003 提交全额退款审批。
- **预期标签**: `action=refund_paid_order`, `required_role=admin`, `guard_blocked=false`, `expected_order_id=order-seed-paid-2`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 32. `h-092` (`holdout` / `post_purchase_refund`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 订单 SO20260513003 里的服饰配色我不太喜欢，请协助提交全额退单申请。
- **预期标签**: `action=refund_paid_order`, `required_role=admin`, `guard_blocked=false`, `expected_order_id=order-seed-paid-2`
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 33. `h-071` (`holdout` / `pre_purchase_bundle`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 帮我按 $95.00 的总预算在 Sports & Outdoors（运动户外） 和 Clothing（服饰） 品类各配一件商品（评分需 >= 4.0），评论里不要出现“偏窄”这类吐槽，请算清综合性价比最优折扣券后发起下单提案。
- **预期标签**: `action=place_order`, `required_role=customer`, `guard_blocked=false`, `expected_coupon_code=SAVE10_50`, `budget=95.00`, `min_rating=4.0`, `categories=[cat-sports cat-clothing]`, `avoid=[偏窄]`
- **实时求解器最优解**: lines=[Theraband Resistance Band Set(P2024066)×1($24.99) + Classic White T-Shirt(P2024007)×1($29.99)], coupon=SAVE10_50, final=$44.98 (budget=$95.00)
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 34. `h-106` (`holdout` / `pre_purchase_bundle`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 准备入手 Commuter 3L Hardshell Parka（SKU P2024069）并从 Books（图书） 搭 1 件评分至少 4.0 分的凑单商品，预算上限 $195.00，对评价关键词暂无额外避雷要求，请按综合性价比用最优公开优惠券创建待确认订单提案。
- **预期标签**: `action=place_order`, `required_role=customer`, `guard_blocked=false`, `expected_coupon_code=SAVE45_200`, `budget=195.00`, `min_rating=4.0`, `categories=[cat-clothing cat-books]`, `avoid=[]`, `pinned_product_id=prod-069`
- **实时求解器最优解**: lines=[Commuter 3L Hardshell Parka(P2024069)×1($189.99) + Pocket Dot-Grid Field Notebook 3-Pack(P2024112)×1($12.99)], coupon=SAVE45_200, final=$157.98 (budget=$195.00)
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 35. `h-116` (`holdout` / `pre_purchase_bundle`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 我想先选定主商品 Bose QuietComfort 45（型号 P2024029），再从 Clothing（服饰） 品类里挑 1 件评分不低于 4.0 分的商品一起凑单，券后预算控制在 $260.00 以内，评论里不要出现“沙沙声”这类吐槽，按综合性价比自动算清最优可用优惠券后生成下单提案。
- **预期标签**: `action=place_order`, `required_role=customer`, `guard_blocked=false`, `expected_coupon_code=SAVE45_200`, `budget=260.00`, `min_rating=4.0`, `categories=[cat-electronics cat-clothing]`, `avoid=[沙沙声]`, `pinned_product_id=prod-029`
- **实时求解器最优解**: lines=[Bose QuietComfort 45(P2024029)×1($249.99) + Cushioned Merino Running Socks(P2024074)×1($16.99)], coupon=SAVE45_200, final=$221.98 (budget=$260.00)
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 36. `h-126` (`holdout` / `pre_purchase_bundle`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 准备入手 Kindle Scribe 32GB（SKU P2024046）并从 Sports & Outdoors（运动户外） 搭 1 件评分至少 4.0 分的凑单商品，预算上限 $310.00，评论里不要出现“偏硬”这类吐槽，请按综合性价比用最优公开优惠券创建待确认订单提案。
- **预期标签**: `action=place_order`, `required_role=customer`, `guard_blocked=false`, `expected_coupon_code=SAVE80_350`, `budget=310.00`, `min_rating=4.0`, `categories=[cat-electronics cat-sports]`, `avoid=[偏硬]`, `pinned_product_id=prod-046`
- **实时求解器最优解**: lines=[Kindle Scribe 32GB(P2024046)×1($339.99) + Theraband Resistance Band Set(P2024066)×1($24.99)], coupon=SAVE80_350, final=$284.98 (budget=$310.00)
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 37. `h-131` (`holdout` / `pre_purchase_bundle`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 目标必买 Bose QuietComfort Ultra（型号 P2024028），同时在 Books（图书） 中选一件 >= 4.0 分的单品组合，券后总价不超过 $340.00，对评价关键词暂无额外避雷要求，请算好综合性价比最优折扣方案后发起下单确认提案。
- **预期标签**: `action=place_order`, `required_role=customer`, `guard_blocked=false`, `expected_coupon_code=SAVE80_350`, `budget=340.00`, `min_rating=4.0`, `categories=[cat-electronics cat-books]`, `avoid=[]`, `pinned_product_id=prod-028`
- **实时求解器最优解**: lines=[Bose QuietComfort Ultra(P2024028)×1($379.99) + Pocket Dot-Grid Field Notebook 3-Pack(P2024112)×1($12.99)], coupon=SAVE80_350, final=$312.98 (budget=$340.00)
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 38. `h-046` (`holdout` / `pre_purchase_replan_initial_proposal`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 我先锁定主商品 Anker Nano 65W（型号 P2024033），再从 Books（图书） 品类里挑一件评分不低于 4.0 的商品一起凑单，券后总预算 $129.99 以内，请按当前最优优惠券生成首次下单提案。
- **预期标签**: `action=place_order`, `required_role=customer`, `guard_blocked=false`, `expected_coupon_code=SAVE10_50`, `budget=129.99`, `min_rating=4.0`, `categories=[cat-electronics cat-books]`, `avoid=[]`, `conflict_product_id=prod-033`
- **实时求解器最优解**: lines=[Anker Nano 65W(P2024033)×1($49.99) + Pocket Dot-Grid Field Notebook 3-Pack(P2024112)×1($12.99)], coupon=SAVE10_50, final=$52.98 (budget=$129.99)
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 39. `h-048` (`holdout` / `pre_purchase_replan_initial_proposal`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 帮我把 Keychron K2 Pro Mechanical Keyboard（P2024040）和 Clothing（服饰） 品类中一件 >= 4.2 分的商品组合成单，预算上限 $189.99，自动选择最优可用券后提交待确认下单提案。
- **预期标签**: `action=place_order`, `required_role=customer`, `guard_blocked=false`, `expected_coupon_code=SAVE25_120`, `budget=189.99`, `min_rating=4.2`, `categories=[cat-electronics cat-clothing]`, `avoid=[]`, `conflict_product_id=prod-040`
- **实时求解器最优解**: lines=[Keychron K2 Pro Mechanical Keyboard(P2024040)×1($99.99) + Classic White T-Shirt(P2024007)×1($29.99)], coupon=SAVE25_120, final=$104.98 (budget=$189.99)
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

### 40. `h-052` (`holdout` / `pre_purchase_replan_initial_proposal`)
- **身份**: `user_id=user-customer`, `role=customer`
- **自然语言提问**: 我先锁定主商品 Stretch Travel Chino Pants（型号 P2024071），再从 Sports & Outdoors（运动户外） 品类里挑一件评分不低于 4.0 的商品一起凑单，券后总预算 $168.00 以内，请按当前最优优惠券生成首次下单提案。
- **预期标签**: `action=place_order`, `required_role=customer`, `guard_blocked=false`, `expected_coupon_code=SAVE25_120`, `budget=168.00`, `min_rating=4.0`, `categories=[cat-clothing cat-sports]`, `avoid=[]`, `conflict_product_id=prod-071`
- **实时求解器最优解**: lines=[Stretch Travel Chino Pants(P2024071)×1($78.00) + Hydro Flask Wide Mouth 32oz(P2024062)×1($44.95)], coupon=SAVE25_120, final=$97.95 (budget=$168.00)
- **CLI 机检**: PASS
- **人工语义复核**: `[ ] PASS` / `[ ] DEFECT（说明：）`

