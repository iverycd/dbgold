import { h } from 'vue'
import { Message, Modal, Textarea } from '@arco-design/web-vue'

export function confirmIncrementalWaiver(approve: (reason: string) => void) {
  let reason = ''
  Modal.confirm({
    title: '确认豁免内容校验',
    content: () => h('div', [
      h('p', '部分表有内容差异或无法校验。请先核对任务详情中的校验结果，再记录接受风险的原因。'),
      h(Textarea, {
        placeholder: '请填写豁免原因，勿录入敏感数据',
        maxLength: 500,
        showWordLimit: true,
        onInput: (value: string) => { reason = value.trim() },
      }),
    ]),
    maskClosable: false,
    okText: '确认豁免并切换',
    cancelText: '取消',
    okButtonProps: { status: 'danger' },
    onBeforeOk: () => {
      if (reason && Array.from(reason).length <= 500) return true
      Message.warning('请填写内容校验豁免原因，最多 500 字')
      return false
    },
    onOk: () => approve(reason),
  })
}
